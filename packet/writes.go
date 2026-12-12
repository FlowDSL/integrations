package packet

import "time"

// Store writes (wave 3): each write packet carries the owner's Approval and
// an IdempotencyKey, and the node refuses one without an approval before it
// reaches the shop. The reads that feed them come first.

// RiskyOrders is flowdsl/shop-risky-orders' answer: orders placed in the
// period that the shop flagged, or that the owner's rules find unusual.
type RiskyOrders struct {
	Since  time.Time    `json:"since"`
	Until  time.Time    `json:"until"`
	Orders []RiskyOrder `json:"orders"`
	// NotChecked counts orders whose "first order" check was skipped
	// (more than MaxFirstOrderChecks in one read).
	NotChecked int  `json:"notChecked,omitempty"`
	Truncated  bool `json:"truncated,omitempty"`
}

// Reasons an order is risky (RiskyOrder.Reasons).
const (
	RiskFlaggedReview   = "flagged_review"   // the shop holds it for a payment review
	RiskFlaggedFraud    = "flagged_fraud"    // the shop or its payment provider marked it as suspected fraud
	RiskFirstOrder      = "first_order"      // the buyer's first order in this shop
	RiskHighValue       = "high_value"       // at or above the owner's amount
	RiskCountriesDiffer = "countries_differ" // billing and shipping countries differ
)

// RiskyOrder is one order for the owner. No name, address or email: the
// countries only.
type RiskyOrder struct {
	Number          string     `json:"number"`
	PlacedAt        *time.Time `json:"placedAt,omitempty"`
	Status          string     `json:"status"`
	ShopStatus      string     `json:"shopStatus,omitempty"`
	Total           *Money     `json:"total,omitempty"`
	Reasons         []string   `json:"reasons"`
	BillingCountry  string     `json:"billingCountry,omitempty"`
	ShippingCountry string     `json:"shippingCountry,omitempty"`
}

// ProductsRequested asks for products by SKU, in one store view ("" for
// the values every store view shares).
type ProductsRequested struct {
	SKUs      []string `json:"skus"`
	StoreView string   `json:"storeView,omitempty"`
}

// Product text fields a flow may read and change (ProductTextChange.Field).
const (
	FieldName             = "name"
	FieldDescription      = "description"
	FieldShortDescription = "shortDescription"
	FieldMetaTitle        = "metaTitle"
	FieldMetaKeywords     = "metaKeywords"
	FieldMetaDescription  = "metaDescription"
)

// TextFields are the fields in the order flows show them.
var TextFields = []string{FieldName, FieldDescription, FieldShortDescription, FieldMetaTitle, FieldMetaKeywords, FieldMetaDescription}

// ProductTexts is flowdsl/shop-product-texts' answer.
type ProductTexts struct {
	StoreView   string        `json:"storeView,omitempty"`
	Items       []ProductText `json:"items"`
	UnknownSKUs []string      `json:"unknownSkus,omitempty"`
}

// ProductText is one product's texts as the shop holds them in the store
// view, with short facts (text attributes) to write from.
type ProductText struct {
	SKU              string        `json:"sku"`
	Name             string        `json:"name"`
	Description      string        `json:"description,omitempty"`
	ShortDescription string        `json:"shortDescription,omitempty"`
	MetaTitle        string        `json:"metaTitle,omitempty"`
	MetaKeywords     string        `json:"metaKeywords,omitempty"`
	MetaDescription  string        `json:"metaDescription,omitempty"`
	Facts            []ProductFact `json:"facts,omitempty"`
}

// Get returns the value of one of TextFields.
func (p ProductText) Get(field string) string {
	switch field {
	case FieldName:
		return p.Name
	case FieldDescription:
		return p.Description
	case FieldShortDescription:
		return p.ShortDescription
	case FieldMetaTitle:
		return p.MetaTitle
	case FieldMetaKeywords:
		return p.MetaKeywords
	case FieldMetaDescription:
		return p.MetaDescription
	}
	return ""
}

// ProductFact is one text attribute of a product (code and value).
type ProductFact struct {
	Code  string `json:"code"`
	Value string `json:"value"`
}

// ProductImages is flowdsl/shop-product-images' answer.
type ProductImages struct {
	StoreView   string            `json:"storeView,omitempty"`
	Items       []ProductImageSet `json:"items"`
	UnknownSKUs []string          `json:"unknownSkus,omitempty"`
}

// ProductImageSet is one product's images.
type ProductImageSet struct {
	SKU    string         `json:"sku"`
	Name   string         `json:"name"`
	Images []ProductImage `json:"images"`
}

// ProductImage is one image with its alt text (label).
type ProductImage struct {
	ID       string   `json:"id"`
	File     string   `json:"file"`
	URL      string   `json:"url,omitempty"`
	Label    string   `json:"label"`
	Roles    []string `json:"roles,omitempty"`
	Position int      `json:"position,omitempty"`
	Disabled bool     `json:"disabled,omitempty"`
}

// PricesRequested asks for prices by SKU (docs/15 §3). PriceList names a
// customer group's or B2B price list; empty is the product's own price.
type PricesRequested struct {
	PriceList string   `json:"priceList,omitempty"`
	SKUs      []string `json:"skus"`
}

// Prices is flowdsl/shop-prices-read's answer.
type Prices struct {
	Items       []PriceItem `json:"items"`
	UnknownSKUs []string    `json:"unknownSkus,omitempty"`
}

// PriceItem is one product's price, and its special prices.
type PriceItem struct {
	SKU      string `json:"sku"`
	Name     string `json:"name"`
	Price    string `json:"price,omitempty"`
	Currency string `json:"currency,omitempty"`
	// PerWebsite: the shop keeps prices per website; the writes here
	// change only the price every website shares, so they refuse it.
	PerWebsite bool           `json:"perWebsite,omitempty"`
	Special    []SpecialPrice `json:"special,omitempty"`
}

// SpecialPrice is a price for a period.
type SpecialPrice struct {
	Price string     `json:"price"`
	From  *time.Time `json:"from,omitempty"`
	To    *time.Time `json:"to,omitempty"`
}

// OrderCancelApproved asks to cancel a customer's order, after the owner's
// OK. Email is the customer who asked: the order's email must be theirs.
type OrderCancelApproved struct {
	OrderNumber    string   `json:"orderNumber"`
	Email          string   `json:"email"`
	Approval       Approval `json:"approval"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

// Outcomes of an order action (OrderCancelResult.Outcome, OrderHoldResult.Outcome).
const (
	OutcomeDone    = "done"    // cancelled or held now
	OutcomeAlready = "already" // it already was: nothing changed
	OutcomeRefused = "refused" // not possible: Reason says why, nothing changed
)

// Why an order action was refused (Reason).
const (
	WhyPaid          = "paid"           // invoiced: it needs a refund, made by hand
	WhyShipped       = "shipped"        // something has shipped
	WhyClosed        = "closed"         // complete, closed or cancelled
	WhyOnHold        = "on_hold"        // the owner holds it
	WhyPaymentReview = "payment_review" // the payment is under review
	WhyShopRefused   = "shop_refused"   // the shop said no without a reason
)

// OrderCancelResult is flowdsl/shop-order-cancel's answer.
type OrderCancelResult struct {
	OrderNumber string `json:"orderNumber"`
	Outcome     string `json:"outcome"`
	Reason      string `json:"reason,omitempty"`
	Status      string `json:"status"`
}

// OrderHoldApproved asks to put an order on hold, after the owner's OK.
type OrderHoldApproved struct {
	OrderNumber    string   `json:"orderNumber"`
	Approval       Approval `json:"approval"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

// OrderHoldResult is flowdsl/shop-order-hold's answer.
type OrderHoldResult struct {
	OrderNumber string `json:"orderNumber"`
	Outcome     string `json:"outcome"`
	Reason      string `json:"reason,omitempty"`
	Status      string `json:"status"`
}

// ProductTextsApproved changes one product's texts in one store view, after
// the owner's OK. Each change says what the owner saw (Was): a field that
// has changed since is not overwritten.
type ProductTextsApproved struct {
	SKU            string              `json:"sku"`
	StoreView      string              `json:"storeView,omitempty"`
	Changes        []ProductTextChange `json:"changes"`
	Approval       Approval            `json:"approval"`
	IdempotencyKey string              `json:"idempotencyKey"`
}

type ProductTextChange struct {
	Field string `json:"field"`
	Value string `json:"value"`
	Was   string `json:"was"`
}

// Outcomes of a compare-and-save write (Outcome).
const (
	SaveSaved     = "saved"     // every change saved (or already there)
	SaveUnchanged = "unchanged" // every value was already the new one
	SaveConflict  = "conflict"  // something changed since the OK: nothing saved
)

// ProductTextsSaved is flowdsl/shop-product-texts-update's answer.
type ProductTextsSaved struct {
	SKU       string   `json:"sku"`
	StoreView string   `json:"storeView,omitempty"`
	Outcome   string   `json:"outcome"`
	Saved     []string `json:"saved"`
	Unchanged []string `json:"unchanged,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
}

// ImageAltApproved changes the alt text (label) of a product's images, after
// the owner's OK.
type ImageAltApproved struct {
	SKU            string           `json:"sku"`
	StoreView      string           `json:"storeView,omitempty"`
	Changes        []ImageAltChange `json:"changes"`
	Approval       Approval         `json:"approval"`
	IdempotencyKey string           `json:"idempotencyKey"`
}

type ImageAltChange struct {
	ImageID string `json:"imageId"`
	Label   string `json:"label"`
	Was     string `json:"was"`
}

// ImageAltSaved is flowdsl/shop-image-alt-update's answer (image ids).
type ImageAltSaved struct {
	SKU       string   `json:"sku"`
	StoreView string   `json:"storeView,omitempty"`
	Outcome   string   `json:"outcome"`
	Saved     []string `json:"saved"`
	Unchanged []string `json:"unchanged,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
}

// Price kinds (PriceChange.Kind).
const (
	PriceBase    = "base"
	PriceSpecial = "special"
)

// PriceChangesApproved changes prices after the owner's OK (docs/15 §3).
type PriceChangesApproved struct {
	PriceList      string        `json:"priceList,omitempty"`
	Changes        []PriceChange `json:"changes"`
	Approval       Approval      `json:"approval"`
	IdempotencyKey string        `json:"idempotencyKey"`
}

// PriceChange is one new price and the one the owner saw (Was; for a
// special price, the special price for the same From and To, or "" when
// there was none).
type PriceChange struct {
	SKU   string     `json:"sku"`
	Kind  string     `json:"kind,omitempty"` // base (default) or special
	Price string     `json:"price"`
	Was   string     `json:"was"`
	From  *time.Time `json:"from,omitempty"`
	To    *time.Time `json:"to,omitempty"`
}

// PricesUpdated is flowdsl/shop-prices-update's answer. When any change
// conflicts, nothing is saved.
type PricesUpdated struct {
	Count     int             `json:"count"`
	Unchanged int             `json:"unchanged,omitempty"`
	Conflicts []PriceConflict `json:"conflicts,omitempty"`
	Failed    []PriceFailure  `json:"failed,omitempty"`
}

// PriceConflict is a price that changed since the owner's OK.
type PriceConflict struct {
	SKU  string `json:"sku"`
	Kind string `json:"kind"`
	Now  string `json:"now"`
}

// PriceFailure is a price the shop refused, with its message.
type PriceFailure struct {
	SKU    string `json:"sku,omitempty"` // when the shop's message names one`
	Reason string `json:"reason"`
}
