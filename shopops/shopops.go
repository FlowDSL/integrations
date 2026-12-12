// Package shopops is the provider-neutral side of the owner's own reads of
// their shop: orders that need them, low stock, a period's sales, returns and
// B2B company accounts. A provider's shop.Shop also implements Reports when
// it can answer them; the rules (what "needs attention" means, how sales add
// up) live here, so every shop answers the same way.
//
// Everything here reads; nothing changes the shop. The answers go to the
// shop's owner, never to a customer.
package shopops

import (
	"context"
	"errors"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// Order is one order as a provider read it for the owner.
type Order struct {
	packet.OwnerOrder
	CustomerID string
	Backorder  bool
	OnHold     bool
	Failed     bool
	Lines      []packet.SalesLine // for sales; may be empty elsewhere

	// Filled by providers that know them (more.go); zero otherwise.
	ToShip   []packet.SalesLine // units still to ship; nil: unknown
	Coupon   string             // the coupon code used, if any
	Discount *packet.Money      // the discount given, positive
	Subtotal *packet.Money      // before discount, shipping and tax
	Guest    bool               // placed without an account
}

// Reports is what a provider implements for the owner's reads. Each list
// method returns at most limit rows and says whether there were more.
type Reports interface {
	// OpenOrders: orders placed at or after since that are not finished
	// (not delivered, shipped, cancelled or refunded), oldest first.
	OpenOrders(ctx context.Context, since time.Time, limit int) ([]Order, bool, error)
	// LowStock: items whose quantity is at or below their own low-stock
	// level, or atOrBelow when they have none.
	LowStock(ctx context.Context, atOrBelow, limit int) ([]packet.StockItem, bool, error)
	// OrdersPlaced: orders placed in [since, until), with their lines.
	OrdersPlaced(ctx context.Context, since, until time.Time, limit int) ([]Order, bool, error)
	// Returns: return requests opened or changed at or after since, or
	// ErrNotSupported when the shop does not expose returns.
	Returns(ctx context.Context, since time.Time, limit int) ([]packet.ShopReturn, bool, error)
	// CompanyAccounts: B2B accounts (customers with a company), each with
	// its unpaid total and oldest unpaid order.
	CompanyAccounts(ctx context.Context, now time.Time, limit int) ([]packet.CompanyAccount, bool, error)
}

// ErrNotSupported means the shop can't answer this read.
var ErrNotSupported = errors.New("shopops: the shop does not offer this")

// Open opens the account's shop and returns its Reports.
func Open(ctx context.Context, acct connect.Account) (Reports, error) {
	s, err := shop.Open(ctx, acct)
	if err != nil {
		return nil, err
	}
	r, ok := s.(Reports)
	if !ok {
		return nil, ErrNotSupported
	}
	return r, nil
}

// Limits on what one read returns.
const (
	MaxOrders   = 200
	MaxItems    = 100
	MaxReturns  = 100
	MaxAccounts = 200
	MaxTopItems = 10
)

// Rules say when an open order needs the owner.
type Rules struct {
	UnpaidAfter    time.Duration // 0: never flag unpaid orders
	UnshippedAfter time.Duration // 0: never flag slow shipping
	PaymentErrors  bool
	Backorders     bool
	OnHold         bool
}

// Review reads the open orders placed in the lookback and keeps those the
// rules flag, oldest first, each with its reasons.
func Review(ctx context.Context, r Reports, rules Rules, now time.Time, lookback time.Duration) (packet.OrdersToReview, error) {
	got, more, err := r.OpenOrders(ctx, now.Add(-lookback), MaxOrders)
	if err != nil {
		return packet.OrdersToReview{}, err
	}
	out := packet.OrdersToReview{CheckedAt: now.UTC(), Orders: []packet.OwnerOrder{}, Open: len(got), Truncated: more}
	for _, o := range got {
		age := time.Duration(0)
		if o.PlacedAt != nil {
			age = now.Sub(*o.PlacedAt)
		}
		var why []string
		switch {
		case o.Failed:
			if rules.PaymentErrors {
				why = append(why, packet.ReasonPaymentError)
			}
		case o.Status == packet.OrderPendingPayment && !o.Paid:
			if rules.UnpaidAfter > 0 && age >= rules.UnpaidAfter {
				why = append(why, packet.ReasonUnpaid)
			}
		case o.Paid || o.Status == packet.OrderProcessing:
			if rules.UnshippedAfter > 0 && age >= rules.UnshippedAfter && !o.Backorder {
				why = append(why, packet.ReasonNotShipped)
			}
		}
		if o.Backorder && rules.Backorders {
			why = append(why, packet.ReasonBackorder)
		}
		if o.OnHold && rules.OnHold {
			why = append(why, packet.ReasonOnHold)
		}
		if len(why) == 0 {
			continue
		}
		oo := o.OwnerOrder
		oo.Reasons = why
		oo.AgeHours = int(age.Hours())
		out.Orders = append(out.Orders, oo)
	}
	sort.SliceStable(out.Orders, func(i, j int) bool { return before(out.Orders[i].PlacedAt, out.Orders[j].PlacedAt) })
	return out, nil
}

// Low reads the low-stock items, lowest quantity first.
func Low(ctx context.Context, r Reports, atOrBelow, limit int, now time.Time) (packet.LowStock, error) {
	if limit < 1 || limit > MaxItems {
		limit = MaxItems
	}
	items, more, err := r.LowStock(ctx, atOrBelow, limit)
	if err != nil {
		return packet.LowStock{}, err
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Quantity < items[j].Quantity })
	if items == nil {
		items = []packet.StockItem{}
	}
	return packet.LowStock{CheckedAt: now.UTC(), Items: items, Truncated: more}, nil
}

// Sales adds up the orders placed in [since, until). Totals count valid
// orders only: not cancelled, refunded, failed or awaiting payment.
func Sales(ctx context.Context, r Reports, since, until time.Time) (packet.SalesSummary, error) {
	got, more, err := r.OrdersPlaced(ctx, since, until, MaxOrders)
	if err != nil {
		return packet.SalesSummary{}, err
	}
	out := packet.SalesSummary{Since: since.UTC(), Until: until.UTC(), Orders: len(got), ByStatus: map[string]int{},
		Totals: []packet.Money{}, TopItems: []packet.SalesLine{}, Truncated: more}
	totals := map[string]*big.Rat{}
	customers := map[string]bool{}
	type key struct{ sku, name string }
	lines := map[key]int{}
	for _, o := range got {
		out.ByStatus[o.Status]++
		if o.CustomerID != "" {
			customers[o.CustomerID] = true
		}
		if !valid(o) {
			continue
		}
		out.Valid++
		if o.Total != nil {
			if v, ok := new(big.Rat).SetString(o.Total.Amount); ok {
				cur := o.Total.Currency
				if totals[cur] == nil {
					totals[cur] = new(big.Rat)
				}
				totals[cur].Add(totals[cur], v)
			}
		}
		for _, l := range o.Lines {
			lines[key{l.SKU, l.Name}] += l.Quantity
		}
	}
	out.Customers = len(customers)
	curs := make([]string, 0, len(totals))
	for c := range totals {
		curs = append(curs, c)
	}
	sort.Strings(curs)
	for _, c := range curs {
		out.Totals = append(out.Totals, packet.Money{Amount: totals[c].FloatString(2), Currency: c})
	}
	for k, q := range lines {
		out.TopItems = append(out.TopItems, packet.SalesLine{SKU: k.sku, Name: k.name, Quantity: q})
	}
	sort.Slice(out.TopItems, func(i, j int) bool {
		a, b := out.TopItems[i], out.TopItems[j]
		if a.Quantity != b.Quantity {
			return a.Quantity > b.Quantity
		}
		return a.Name < b.Name
	})
	if len(out.TopItems) > MaxTopItems {
		out.TopItems = out.TopItems[:MaxTopItems]
	}
	return out, nil
}

func valid(o Order) bool {
	switch o.Status {
	case packet.OrderCancelled, packet.OrderRefunded, packet.OrderFailed, packet.OrderPendingPayment:
		return false
	}
	return !o.Failed
}

// ListReturns reads the returns opened or changed since, oldest first. A shop
// that does not expose returns gives Supported false and no error.
func ListReturns(ctx context.Context, r Reports, since, now time.Time) (packet.ReturnsToReview, error) {
	out := packet.ReturnsToReview{CheckedAt: now.UTC(), Supported: true, Returns: []packet.ShopReturn{}}
	got, more, err := r.Returns(ctx, since, MaxReturns)
	if errors.Is(err, ErrNotSupported) {
		out.Supported = false
		return out, nil
	}
	if err != nil {
		return packet.ReturnsToReview{}, err
	}
	for i := range got {
		got[i].CustomerText = cut(got[i].CustomerText, 2000)
	}
	sort.SliceStable(got, func(i, j int) bool { return before(got[i].RequestedAt, got[j].RequestedAt) })
	out.Returns, out.Truncated = append(out.Returns, got...), more
	return out, nil
}

// Accounts reads the B2B accounts and keeps those new since since, and
// those over their limit, overdue or rated high risk.
func Accounts(ctx context.Context, r Reports, since, now time.Time) (packet.CompanyAccounts, error) {
	got, more, err := r.CompanyAccounts(ctx, now, MaxAccounts)
	if err != nil {
		return packet.CompanyAccounts{}, err
	}
	out := packet.CompanyAccounts{CheckedAt: now.UTC(), New: []packet.CompanyAccount{}, Attention: []packet.CompanyAccount{}, Truncated: more}
	for _, a := range got {
		if a.CreatedAt != nil && !a.CreatedAt.Before(since) {
			out.New = append(out.New, a)
		}
		if a.OverLimit || a.Overdue || a.Risk == packet.RiskHigh {
			out.Attention = append(out.Attention, a)
		}
	}
	sort.SliceStable(out.New, func(i, j int) bool { return before(out.New[i].CreatedAt, out.New[j].CreatedAt) })
	sort.SliceStable(out.Attention, func(i, j int) bool {
		return out.Attention[i].OldestUnpaidDays > out.Attention[j].OldestUnpaidDays
	})
	return out, nil
}

// Credit works out an account's unpaid position from its unpaid orders'
// totals and ages: over the limit when the limit is set and the unpaid total
// is above it (not worked out when the unpaid orders are in more than one
// currency, since the limit has one); overdue when PaymentDays is set and an unpaid order is older.
func Credit(a *packet.CompanyAccount, unpaid []Order, now time.Time) {
	sum := new(big.Rat)
	cur, mixed := "", false
	oldest := 0
	for i, o := range unpaid {
		if o.Total != nil {
			if v, ok := new(big.Rat).SetString(o.Total.Amount); ok {
				sum.Add(sum, v)
				if i > 0 && o.Total.Currency != cur {
					mixed = true
				}
				cur = o.Total.Currency
			}
		}
		if o.PlacedAt != nil {
			if d := int(now.Sub(*o.PlacedAt).Hours() / 24); d > oldest {
				oldest = d
			}
		}
	}
	a.UnpaidOrders = len(unpaid)
	if len(unpaid) > 0 {
		a.OldestUnpaidDays = oldest
		if !mixed { // orders in several currencies don't add up to one amount
			a.Unpaid = &packet.Money{Amount: sum.FloatString(2), Currency: cur}
		}
	}
	if a.CreditLimit != nil && !mixed {
		if lim, ok := new(big.Rat).SetString(a.CreditLimit.Amount); ok && lim.Sign() > 0 && sum.Cmp(lim) > 0 {
			a.OverLimit = true
		}
	}
	a.Overdue = a.PaymentDays > 0 && len(unpaid) > 0 && oldest > a.PaymentDays
}

func before(a, b *time.Time) bool { return a != nil && (b == nil || a.Before(*b)) }

func cut(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
