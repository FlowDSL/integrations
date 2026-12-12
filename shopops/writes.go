package shopops

// Store writes the owner approved (wave 3), and the reads that feed them.
//
// The rules every write keeps, whichever shop it goes to:
//   - The node refuses a packet without the owner's approval before it
//     opens the shop (nodes); these functions assume it was checked.
//   - Money never moves. A paid order is not cancelled (it needs a refund,
//     made by hand); nothing here refunds, credits or charges.
//   - Compare before saving. A product text, alt text or price is changed
//     only when the shop still holds what the owner saw (Was). If anything
//     changed since the OK, nothing is saved and the answer says what.
//   - Saving the same approved change again changes nothing (an order
//     already cancelled or held is "already"; a value already saved is
//     "unchanged"), so a retried run is safe.
//   - A customer's cancellation is checked against the order's own email,
//     as the order lookup's buyer check does.

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// OpenAs opens the account's shop and returns it as T, or ErrNotSupported
// when its connector does not offer T.
func OpenAs[T any](ctx context.Context, acct connect.Account) (T, error) {
	var zero T
	s, err := shop.Open(ctx, acct)
	if err != nil {
		return zero, err
	}
	t, ok := s.(T)
	if !ok {
		return zero, ErrNotSupported
	}
	return t, nil
}

// Errors a write returns before it changes anything.
var (
	ErrOrderNotFound   = errors.New("shopops: no order with that number")
	ErrNotTheBuyer     = errors.New("shopops: the order's email is not the asker's")
	ErrAmbiguousOrder  = errors.New("shopops: more than one order has that number")
	ErrProductNotFound = errors.New("shopops: no product with that SKU")
	ErrPerWebsitePrice = errors.New("shopops: this shop keeps prices per website; only the shared price can be changed")
)

// InvalidError is a write request that breaks a rule here; nothing was sent.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return "shopops: " + e.Reason }

func invalid(format string, a ...any) error { return &InvalidError{Reason: fmt.Sprintf(format, a...)} }

// Limits on one write.
const (
	MaxRiskOrders       = 200
	MaxFirstOrderChecks = 50
	MaxProducts         = 50
	MaxPriceChanges     = 200
)

// ---- Orders: cancel and hold ----

// OrderState is an order as a write needs it.
type OrderState struct {
	ID         string // the shop's own id, for the write
	Number     string
	Email      string // the order's email, for the buyer check only
	Status     string // packet.Order* status
	ShopStatus string
	Cancelled  bool
	Closed     bool // complete or closed
	OnHold     bool
	Review     bool // payment under review
	Invoiced   bool // anything invoiced (paid)
	Shipped    bool // anything shipped
}

// OrderActions is what a provider implements to cancel and hold orders.
// OrdersNumbered returns the orders whose number is number (usually one).
// Cancel and Hold report false when the shop declined without an error.
type OrderActions interface {
	OrdersNumbered(ctx context.Context, number string) ([]OrderState, error)
	Cancel(ctx context.Context, id string) (bool, error)
	Hold(ctx context.Context, id string) (bool, error)
}

// CancelOrder cancels a customer's order after the owner's OK: only when the
// asker's email is the order's, and nothing on it is paid or shipped.
func CancelOrder(ctx context.Context, a OrderActions, req packet.OrderCancelApproved) (packet.OrderCancelResult, error) {
	number := shop.NormalizeNumber(req.OrderNumber)
	email := shop.NormalizeEmail(req.Email)
	if number == "" || email == "" {
		return packet.OrderCancelResult{}, invalid("orderNumber and email must be an order number and an address")
	}
	all, err := a.OrdersNumbered(ctx, number)
	if err != nil {
		return packet.OrderCancelResult{}, err
	}
	if len(all) == 0 {
		return packet.OrderCancelResult{}, ErrOrderNotFound
	}
	var mine []OrderState
	for _, o := range all {
		if shop.NormalizeEmail(o.Email) == email {
			mine = append(mine, o)
		}
	}
	switch {
	case len(mine) == 0:
		return packet.OrderCancelResult{}, ErrNotTheBuyer
	case len(mine) > 1:
		return packet.OrderCancelResult{}, ErrAmbiguousOrder
	}
	o := mine[0]
	out := packet.OrderCancelResult{OrderNumber: o.Number, Status: o.Status}
	why := ""
	switch {
	case o.Cancelled:
		out.Outcome = packet.OutcomeAlready
		return out, nil
	case o.Closed:
		why = packet.WhyClosed
	case o.Review:
		why = packet.WhyPaymentReview
	case o.OnHold:
		why = packet.WhyOnHold
	case o.Shipped:
		why = packet.WhyShipped
	case o.Invoiced:
		why = packet.WhyPaid
	}
	if why != "" {
		out.Outcome, out.Reason = packet.OutcomeRefused, why
		return out, nil
	}
	ok, err := a.Cancel(ctx, o.ID)
	if err != nil {
		return packet.OrderCancelResult{}, err
	}
	if !ok {
		out.Outcome, out.Reason = packet.OutcomeRefused, packet.WhyShopRefused
		return out, nil
	}
	out.Outcome, out.Status = packet.OutcomeDone, packet.OrderCancelled
	return out, nil
}

// HoldOrder puts the owner's order on hold after their OK.
func HoldOrder(ctx context.Context, a OrderActions, req packet.OrderHoldApproved) (packet.OrderHoldResult, error) {
	number := shop.NormalizeNumber(req.OrderNumber)
	if number == "" {
		return packet.OrderHoldResult{}, invalid("orderNumber must be an order number")
	}
	all, err := a.OrdersNumbered(ctx, number)
	if err != nil {
		return packet.OrderHoldResult{}, err
	}
	switch {
	case len(all) == 0:
		return packet.OrderHoldResult{}, ErrOrderNotFound
	case len(all) > 1:
		return packet.OrderHoldResult{}, ErrAmbiguousOrder
	}
	o := all[0]
	out := packet.OrderHoldResult{OrderNumber: o.Number, Status: o.Status}
	switch {
	case o.OnHold:
		out.Outcome = packet.OutcomeAlready
		return out, nil
	case o.Cancelled || o.Closed:
		out.Outcome, out.Reason = packet.OutcomeRefused, packet.WhyClosed
		return out, nil
	case o.Review:
		out.Outcome, out.Reason = packet.OutcomeRefused, packet.WhyPaymentReview
		return out, nil
	}
	ok, err := a.Hold(ctx, o.ID)
	if err != nil {
		return packet.OrderHoldResult{}, err
	}
	if !ok {
		out.Outcome, out.Reason = packet.OutcomeRefused, packet.WhyShopRefused
		return out, nil
	}
	out.Outcome, out.Status = packet.OutcomeDone, packet.OrderOnHold
	return out, nil
}

// ---- Risky orders (a read) ----

// RiskOrder is an open order with the facts the risk rules use.
type RiskOrder struct {
	packet.RiskyOrder        // Reasons empty
	Review            bool   // the shop holds it for a payment review
	Fraud             bool   // marked as suspected fraud
	Value             string // the order's value in the shop's base currency, for HighValue
	Buyer             string // the provider's key for the buyer (their email), never in a packet
}

// RiskReads is what a provider implements for flowdsl/shop-risky-orders.
// RiskOrders: open orders (not on hold, cancelled or finished) placed in
// [since, until), oldest first. EarlierOrder: whether buyer placed any
// order before at.
type RiskReads interface {
	RiskOrders(ctx context.Context, since, until time.Time, limit int) ([]RiskOrder, bool, error)
	EarlierOrder(ctx context.Context, buyer string, at time.Time) (bool, error)
}

// RiskRules say which unusual orders the owner wants to see. Orders the
// shop flagged (payment review, suspected fraud) are always listed.
type RiskRules struct {
	HighValue       string // in the shop's base currency; "" or 0: off
	FirstOrder      bool
	CountriesDiffer bool
}

// Risky lists the orders placed in [since, until) that the shop flagged or
// the rules find unusual, oldest first.
func Risky(ctx context.Context, rr RiskReads, rules RiskRules, since, until time.Time) (packet.RiskyOrders, error) {
	var high *big.Rat
	if v := strings.TrimSpace(rules.HighValue); v != "" {
		r, ok := new(big.Rat).SetString(v)
		if !ok || r.Sign() < 0 {
			return packet.RiskyOrders{}, invalid("highValue must be a positive amount")
		}
		if r.Sign() > 0 {
			high = r
		}
	}
	got, more, err := rr.RiskOrders(ctx, since, until, MaxRiskOrders)
	if err != nil {
		return packet.RiskyOrders{}, err
	}
	out := packet.RiskyOrders{Since: since.UTC(), Until: until.UTC(), Orders: []packet.RiskyOrder{}, Truncated: more}
	checks := 0
	for _, o := range got {
		var why []string
		if o.Review {
			why = append(why, packet.RiskFlaggedReview)
		}
		if o.Fraud {
			why = append(why, packet.RiskFlaggedFraud)
		}
		if high != nil {
			if v, ok := new(big.Rat).SetString(o.Value); ok && v.Cmp(high) >= 0 {
				why = append(why, packet.RiskHighValue)
			}
		}
		if rules.CountriesDiffer && o.BillingCountry != "" && o.ShippingCountry != "" && o.BillingCountry != o.ShippingCountry {
			why = append(why, packet.RiskCountriesDiffer)
		}
		if rules.FirstOrder && o.Buyer != "" && o.PlacedAt != nil {
			if checks >= MaxFirstOrderChecks {
				out.NotChecked++
			} else {
				checks++
				earlier, err := rr.EarlierOrder(ctx, o.Buyer, *o.PlacedAt)
				if err != nil {
					return packet.RiskyOrders{}, err
				}
				if !earlier {
					why = append(why, packet.RiskFirstOrder)
				}
			}
		}
		if len(why) == 0 {
			continue
		}
		ro := o.RiskyOrder
		ro.Reasons = why
		out.Orders = append(out.Orders, ro)
	}
	sort.SliceStable(out.Orders, func(i, j int) bool { return before(out.Orders[i].PlacedAt, out.Orders[j].PlacedAt) })
	return out, nil
}

// ---- Product texts and alt text ----

// ProductEdits is what a provider implements to read and save product texts
// and image labels in a store view ("" for the shared values).
type ProductEdits interface {
	ProductTexts(ctx context.Context, storeView string, skus []string) ([]packet.ProductText, []string, error)
	SaveProductTexts(ctx context.Context, storeView, sku string, values map[string]string) error
	ProductImages(ctx context.Context, storeView string, skus []string) ([]packet.ProductImageSet, []string, error)
	SaveImageLabels(ctx context.Context, storeView, sku string, labels map[string]string) error
}

// CheckSKUs returns the SKUs trimmed and without duplicates.
func CheckSKUs(skus []string, max int) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, s := range skus {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, invalid("no SKU")
	}
	if len(out) > max {
		return nil, invalid("at most %d SKUs at once", max)
	}
	return out, nil
}

// same reports whether two texts are equal for the compare: line endings
// and the spaces around them don't count.
func same(a, b string) bool { return tidy(a) == tidy(b) }

func tidy(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }

// SaveTexts saves approved text changes when the shop still holds what the
// owner saw; otherwise nothing.
func SaveTexts(ctx context.Context, pe ProductEdits, req packet.ProductTextsApproved) (packet.ProductTextsSaved, error) {
	out := packet.ProductTextsSaved{SKU: strings.TrimSpace(req.SKU), StoreView: req.StoreView, Saved: []string{}}
	if out.SKU == "" || len(req.Changes) == 0 {
		return out, invalid("a SKU and at least one change")
	}
	seen := map[string]bool{}
	for _, c := range req.Changes {
		if !known(c.Field) || seen[c.Field] {
			return out, invalid("field %q is unknown or given twice", c.Field)
		}
		seen[c.Field] = true
		if c.Field == packet.FieldName && tidy(c.Value) == "" {
			return out, invalid("a product's name can't be empty")
		}
	}
	items, _, err := pe.ProductTexts(ctx, req.StoreView, []string{out.SKU})
	if err != nil {
		return out, err
	}
	if len(items) != 1 {
		return out, ErrProductNotFound
	}
	now := items[0]
	values := map[string]string{}
	for _, c := range req.Changes {
		cur := now.Get(c.Field)
		switch {
		case same(cur, c.Value):
			out.Unchanged = append(out.Unchanged, c.Field)
		case !same(cur, c.Was):
			out.Conflicts = append(out.Conflicts, c.Field)
		default:
			values[c.Field] = c.Value
		}
	}
	return finish(out, values, func() error { return pe.SaveProductTexts(ctx, req.StoreView, out.SKU, values) })
}

func finish(out packet.ProductTextsSaved, values map[string]string, save func() error) (packet.ProductTextsSaved, error) {
	switch {
	case len(out.Conflicts) > 0:
		out.Outcome = packet.SaveConflict
		return out, nil
	case len(values) == 0:
		out.Outcome = packet.SaveUnchanged
		return out, nil
	}
	if err := save(); err != nil {
		return out, err
	}
	for f := range values {
		out.Saved = append(out.Saved, f)
	}
	sort.Strings(out.Saved)
	out.Outcome = packet.SaveSaved
	return out, nil
}

func known(field string) bool {
	for _, f := range packet.TextFields {
		if f == field {
			return true
		}
	}
	return false
}

// SaveAltTexts saves approved image labels when the shop still holds what
// the owner saw; otherwise nothing.
func SaveAltTexts(ctx context.Context, pe ProductEdits, req packet.ImageAltApproved) (packet.ImageAltSaved, error) {
	out := packet.ImageAltSaved{SKU: strings.TrimSpace(req.SKU), StoreView: req.StoreView, Saved: []string{}}
	if out.SKU == "" || len(req.Changes) == 0 {
		return out, invalid("a SKU and at least one change")
	}
	seen := map[string]bool{}
	for _, c := range req.Changes {
		if strings.TrimSpace(c.ImageID) == "" || seen[c.ImageID] {
			return out, invalid("image %q is empty or given twice", c.ImageID)
		}
		seen[c.ImageID] = true
	}
	sets, _, err := pe.ProductImages(ctx, req.StoreView, []string{out.SKU})
	if err != nil {
		return out, err
	}
	if len(sets) != 1 {
		return out, ErrProductNotFound
	}
	labels := map[string]string{}
	have := map[string]packet.ProductImage{}
	for _, im := range sets[0].Images {
		have[im.ID] = im
	}
	for _, c := range req.Changes {
		im, ok := have[c.ImageID]
		switch {
		case !ok:
			out.Conflicts = append(out.Conflicts, c.ImageID) // removed since the OK
		case same(im.Label, c.Label):
			out.Unchanged = append(out.Unchanged, c.ImageID)
		case !same(im.Label, c.Was):
			out.Conflicts = append(out.Conflicts, c.ImageID)
		default:
			labels[c.ImageID] = c.Label
		}
	}
	t, err := finish(packet.ProductTextsSaved{Unchanged: out.Unchanged, Conflicts: out.Conflicts, Saved: []string{}}, labels,
		func() error { return pe.SaveImageLabels(ctx, req.StoreView, out.SKU, labels) })
	out.Outcome, out.Saved = t.Outcome, t.Saved
	return out, err
}

// ---- Prices ----

// PriceEdits is what a provider implements to read and change prices
// (docs/15 §3). priceList "" is the product's own price.
type PriceEdits interface {
	Prices(ctx context.Context, priceList string, skus []string) ([]packet.PriceItem, []string, error)
	SavePrices(ctx context.Context, priceList string, changes []packet.PriceChange) ([]packet.PriceFailure, error)
}

func rat(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

// samePrice compares decimal prices by value ("19.9" is "19.9000"); two
// empty prices are the same.
func samePrice(a, b string) bool {
	ra, oka := rat(a)
	rb, okb := rat(b)
	if !oka || !okb {
		return strings.TrimSpace(a) == "" && strings.TrimSpace(b) == ""
	}
	return ra.Cmp(rb) == 0
}

// UpdatePrices saves approved prices when every one is still what the owner
// saw; if any changed since, nothing is saved.
func UpdatePrices(ctx context.Context, pe PriceEdits, req packet.PriceChangesApproved) (packet.PricesUpdated, error) {
	out := packet.PricesUpdated{}
	if len(req.Changes) == 0 || len(req.Changes) > MaxPriceChanges {
		return out, invalid("between 1 and %d price changes", MaxPriceChanges)
	}
	type key struct{ sku, kind, from, to string }
	seen := map[key]bool{}
	var skus []string
	changes := make([]packet.PriceChange, 0, len(req.Changes))
	for _, c := range req.Changes {
		c.SKU = strings.TrimSpace(c.SKU)
		if c.Kind == "" {
			c.Kind = packet.PriceBase
		}
		p, ok := rat(c.Price)
		if c.SKU == "" || !ok || p.Sign() <= 0 {
			return out, invalid("%q: a SKU and a price above zero", c.SKU)
		}
		switch c.Kind {
		case packet.PriceBase:
			if c.From != nil || c.To != nil {
				return out, invalid("%s: a base price has no from or to", c.SKU)
			}
		case packet.PriceSpecial:
			if c.From == nil || c.To == nil || !c.From.Before(*c.To) {
				return out, invalid("%s: a special price needs from before to", c.SKU)
			}
		default:
			return out, invalid("%s: kind %q is unknown", c.SKU, c.Kind)
		}
		k := key{c.SKU, c.Kind, stamp(c.From), stamp(c.To)}
		if seen[k] {
			return out, invalid("%s: the same price is changed twice", c.SKU)
		}
		seen[k] = true
		skus = append(skus, c.SKU)
		changes = append(changes, c)
	}
	skus, err := CheckSKUs(skus, MaxPriceChanges)
	if err != nil {
		return out, err
	}
	items, unknown, err := pe.Prices(ctx, req.PriceList, skus)
	if err != nil {
		return out, err
	}
	if len(unknown) > 0 {
		return out, fmt.Errorf("%w: %s", ErrProductNotFound, strings.Join(unknown, ", "))
	}
	now := map[string]packet.PriceItem{}
	for _, it := range items {
		now[it.SKU] = it
	}
	var save []packet.PriceChange
	for _, c := range changes {
		it, ok := now[c.SKU]
		if !ok {
			return out, fmt.Errorf("%w: %s", ErrProductNotFound, c.SKU)
		}
		if it.PerWebsite {
			return out, fmt.Errorf("%w (%s)", ErrPerWebsitePrice, c.SKU)
		}
		cur := it.Price
		if c.Kind == packet.PriceSpecial {
			cur = ""
			for _, sp := range it.Special {
				if stamp(sp.From) == stamp(c.From) && stamp(sp.To) == stamp(c.To) {
					cur = sp.Price
				}
			}
		}
		switch {
		case samePrice(cur, c.Price):
			out.Unchanged++
		case !samePrice(cur, c.Was):
			out.Conflicts = append(out.Conflicts, packet.PriceConflict{SKU: c.SKU, Kind: c.Kind, Now: cur})
		default:
			save = append(save, c)
		}
	}
	if len(out.Conflicts) > 0 || len(save) == 0 {
		return out, nil
	}
	failed, err := pe.SavePrices(ctx, req.PriceList, save)
	if err != nil {
		return out, err
	}
	out.Failed = failed
	out.Count = len(save) - len(failed)
	return out, nil
}

func stamp(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
