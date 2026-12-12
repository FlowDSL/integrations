package packet

import "time"

// More of the owner's own reads (wave 2 of the store-operations catalog):
// shop-shipping-digest, shop-refunds-list, shop-slow-movers,
// shop-catalog-gaps, shop-coupon-check, shop-carts-left, shop-order-pace,
// and shop-invoice-lookup, which answers a customer after the buyer check.
// Like the first reads they change nothing and carry no customer address,
// phone, email or payment details.

// PickLine is one product to pick for the orders waiting to ship.
type PickLine struct {
	SKU      string `json:"sku,omitempty"`
	Name     string `json:"name"`
	Quantity int    `json:"quantity"`
	Orders   int    `json:"orders"` // orders that need it
}

// ShippedParcel is one parcel the shop recorded as sent (the owner's view; Shipment is the customer's).
type ShippedParcel struct {
	ID          string     `json:"id"`
	OrderNumber string     `json:"orderNumber"`
	ShippedAt   *time.Time `json:"shippedAt,omitempty"`
	Carriers    []string   `json:"carriers"` // carrier titles; empty when untracked
	Tracked     bool       `json:"tracked"`
	Items       int        `json:"items"` // units
}

// ShippingDigest is what to pick and pack now, and what shipped in the
// period. ToShip counts paid or processing orders that are not on hold.
type ShippingDigest struct {
	CheckedAt         time.Time       `json:"checkedAt"`
	Since             time.Time       `json:"since"`
	Until             time.Time       `json:"until"`
	ToShip            int             `json:"toShip"`
	OldestToShipHours int             `json:"oldestToShipHours,omitempty"`
	ToPick            []PickLine      `json:"toPick"`
	Shipped           []ShippedParcel `json:"shipped"`
	Untracked         int             `json:"untracked"` // shipped without a tracking number
	Truncated         bool            `json:"truncated"`
}

// Credit memo states (CreditMemo.Status).
const (
	MemoOpen      = "open" // made, money not yet sent back (an offline refund)
	MemoRefunded  = "refunded"
	MemoCancelled = "cancelled"
	MemoUnknown   = "unknown"
)

// CreditMemo is a refund document the shop made against an order.
type CreditMemo struct {
	ID          string     `json:"id"`
	OrderNumber string     `json:"orderNumber"`
	CreatedAt   *time.Time `json:"createdAt,omitempty"`
	Total       *Money     `json:"total,omitempty"`
	Status      string     `json:"status"`
}

// RefundsToMake is the owner's refund to-do: returns received with no
// refund document yet, refund documents still open, and those made in the
// period. Flows never refund; the owner does.
type RefundsToMake struct {
	CheckedAt        time.Time    `json:"checkedAt"`
	Since            time.Time    `json:"since"`
	Until            time.Time    `json:"until"`
	ReturnsSupported bool         `json:"returnsSupported"`
	ToRefund         []ShopReturn `json:"toRefund"`
	OpenMemos        []CreditMemo `json:"openMemos"`
	Made             []CreditMemo `json:"made"`
	MadeTotals       []Money      `json:"madeTotals"`
	Truncated        bool         `json:"truncated"`
}

// Invoice states (Invoice.Status).
const (
	InvoiceOpen      = "open" // issued, not paid
	InvoicePaid      = "paid"
	InvoiceCancelled = "cancelled"
	InvoiceUnknown   = "unknown"
)

// InvoiceLine is one line of an invoice. Amounts are the shop's decimal
// text in the invoice's currency.
type InvoiceLine struct {
	SKU      string `json:"sku,omitempty"`
	Name     string `json:"name"`
	Quantity int    `json:"quantity"`
	Price    string `json:"price,omitempty"`
	Total    string `json:"total,omitempty"`
}

// Invoice is an invoice's details, as the buyer may be told them. It has no
// address or payment details; the shop's own PDF stays in the shop.
type Invoice struct {
	Number      string        `json:"number"`
	OrderNumber string        `json:"orderNumber"`
	CreatedAt   *time.Time    `json:"createdAt,omitempty"`
	Status      string        `json:"status"`
	Currency    string        `json:"currency,omitempty"`
	Subtotal    string        `json:"subtotal,omitempty"`
	Tax         string        `json:"tax,omitempty"`
	Shipping    string        `json:"shipping,omitempty"`
	Discount    string        `json:"discount,omitempty"`
	Total       string        `json:"total"`
	Lines       []InvoiceLine `json:"lines"`
}

// InvoiceLookup is the invoices of the asker's orders. Like OrderLookup it
// is empty unless Match is OrderMatch.
type InvoiceLookup struct {
	Match       string    `json:"match"`
	LookedUpBy  string    `json:"lookedUpBy"`
	OrderNumber string    `json:"orderNumber,omitempty"`
	Invoices    []Invoice `json:"invoices"`
	// NotInvoiced lists the asker's orders that have no invoice yet.
	NotInvoiced []string `json:"notInvoiced"`
}

// SlowMover is a product with stock on hand that sold little in the period.
type SlowMover struct {
	SKU      string `json:"sku,omitempty"`
	Name     string `json:"name"`
	Variant  string `json:"variant,omitempty"`
	Quantity int    `json:"quantity"` // on hand
	Sold     int    `json:"sold"`     // units in the period
	// Value is quantity times the product's price, in the shop's base
	// currency, when the shop gives a price.
	Value *Money `json:"value,omitempty"`
}

// SlowMovers is the products with the most stock and the fewest sales in
// the period, highest value first (quantity when there is no price).
type SlowMovers struct {
	CheckedAt time.Time   `json:"checkedAt"`
	Since     time.Time   `json:"since"`
	Until     time.Time   `json:"until"`
	Items     []SlowMover `json:"items"`
	Checked   int         `json:"checked"` // stock lines read
	// SalesTruncated: more orders in the period than were read, so sales
	// may be counted too low and an item listed that did sell.
	SalesTruncated bool `json:"salesTruncated"`
	Truncated      bool `json:"truncated"`
}

// What a catalog product can be missing (CatalogGap.Missing).
const (
	GapDescription      = "description"
	GapShortDescription = "short_description"
	GapImage            = "image"
	GapWeight           = "weight"
	GapPrice            = "price"
	GapMetaTitle        = "meta_title"
	GapMetaDescription  = "meta_description"
)

// CatalogProduct is what a gap check needs to know of one product in one
// store view. It carries no text, only what is there.
type CatalogProduct struct {
	SKU              string `json:"sku"`
	Name             string `json:"name"`
	StoreView        string `json:"storeView,omitempty"`
	Enabled          bool   `json:"enabled"`
	Visible          bool   `json:"visible"`  // shown in the catalog or search
	Physical         bool   `json:"physical"` // ships, so it needs a weight
	DescriptionChars int    `json:"descriptionChars"`
	ShortDescChars   int    `json:"shortDescChars"`
	Images           int    `json:"images"`
	HasWeight        bool   `json:"hasWeight"`
	HasPrice         bool   `json:"hasPrice"`
	HasMetaTitle     bool   `json:"hasMetaTitle"`
	HasMetaDesc      bool   `json:"hasMetaDesc"`
}

// CatalogGap is one product missing something in one store view.
type CatalogGap struct {
	SKU       string   `json:"sku"`
	Name      string   `json:"name"`
	StoreView string   `json:"storeView,omitempty"`
	Missing   []string `json:"missing"`
}

// CatalogGaps is the products missing what the owner requires, by store
// view, and how many products miss each field.
type CatalogGaps struct {
	CheckedAt  time.Time      `json:"checkedAt"`
	StoreViews []string       `json:"storeViews"`
	Checked    int            `json:"checked"` // product rows checked
	Products   []CatalogGap   `json:"products"`
	ByField    map[string]int `json:"byField"`
	Truncated  bool           `json:"truncated"`
}

// Coupon is a coupon code with its limits, as the shop keeps them.
type Coupon struct {
	Code        string     `json:"code"`
	Rule        string     `json:"rule,omitempty"`
	UsageLimit  int        `json:"usageLimit,omitempty"` // 0: no limit
	PerCustomer int        `json:"perCustomer,omitempty"`
	TimesUsed   int        `json:"timesUsed"`
	Expires     *time.Time `json:"expires,omitempty"`
}

// Reasons a coupon is flagged (CouponUse.Reasons).
const (
	CouponManyUses     = "used_more_than_expected"
	CouponNewAccounts  = "new_accounts"
	CouponBigDiscount  = "discount_above_limit"
	CouponNearLimit    = "near_usage_limit"
	CouponOverLimit    = "over_usage_limit"
	CouponGuestRepeats = "guest_orders"
)

// CouponUse is one coupon's use in the period.
type CouponUse struct {
	Code               string   `json:"code"`
	Rule               string   `json:"rule,omitempty"`
	Orders             int      `json:"orders"`
	Guests             int      `json:"guests"`      // orders without an account
	NewAccounts        int      `json:"newAccounts"` // orders by accounts made shortly before
	TopDiscountPercent int      `json:"topDiscountPercent"`
	Discounts          []Money  `json:"discounts"` // per currency, positive
	UsageLimit         int      `json:"usageLimit,omitempty"`
	TimesUsed          int      `json:"timesUsed,omitempty"`
	Reasons            []string `json:"reasons"`
}

// CouponReport is the coupons used in the period, flagged ones first.
type CouponReport struct {
	CheckedAt   time.Time   `json:"checkedAt"`
	Since       time.Time   `json:"since"`
	Until       time.Time   `json:"until"`
	Orders      int         `json:"orders"`     // orders read
	WithCoupon  int         `json:"withCoupon"` // of which used a coupon
	Coupons     []CouponUse `json:"coupons"`    // flagged first, then by orders
	Flagged     int         `json:"flagged"`
	LimitsKnown bool        `json:"limitsKnown"` // the shop's coupon limits were read
	Truncated   bool        `json:"truncated"`
}

// LeftCart is a cart with items that was left without an order. It says
// whether the shopper had an account, never who they are.
type LeftCart struct {
	ID         string      `json:"id"`
	CreatedAt  *time.Time  `json:"createdAt,omitempty"`
	UpdatedAt  *time.Time  `json:"updatedAt,omitempty"`
	Items      int         `json:"items"`
	Value      *Money      `json:"value,omitempty"`
	Registered bool        `json:"registered"`
	Lines      []SalesLine `json:"lines"`
}

// CartsLeft is the carts left in the period, highest value first.
type CartsLeft struct {
	CheckedAt  time.Time   `json:"checkedAt"`
	Since      time.Time   `json:"since"`
	Until      time.Time   `json:"until"`
	Count      int         `json:"count"`
	Registered int         `json:"registered"`
	Totals     []Money     `json:"totals"`
	Carts      []LeftCart  `json:"carts"`
	TopItems   []SalesLine `json:"topItems"`
	Truncated  bool        `json:"truncated"`
}

// Pace signals (OrderPace.Signal).
const (
	PaceNormal  = "normal"
	PaceStopped = "stopped" // no orders where there usually are some
	PaceLow     = "low"
	PaceSpike   = "spike"
	PaceTooFew  = "too_few_to_tell" // the usual is too small to judge
)

// OrderPace compares the orders in the last window with the same window on
// the same weekday in past weeks.
type OrderPace struct {
	CheckedAt time.Time `json:"checkedAt"`
	Since     time.Time `json:"since"`
	Until     time.Time `json:"until"`
	Orders    int       `json:"orders"`
	Past      []int     `json:"past"` // the same window 1, 2, … weeks back
	Usual     int       `json:"usual"`
	Signal    string    `json:"signal"`
	Truncated bool      `json:"truncated"`
}
