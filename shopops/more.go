package shopops

import (
	"context"
	"errors"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// More of the owner's reads (wave 2 of the store-operations catalog). Each
// is its own small interface: a provider implements the ones its API can
// answer, and a read it can't answer is ErrNotSupported. As in Reports, the
// rules live here so every shop answers the same way.

// Shipping lists the parcels the shop recorded as sent in [since, until).
type Shipping interface {
	Shipments(ctx context.Context, since, until time.Time, limit int) ([]packet.ShippedParcel, bool, error)
}

// Refunds lists the refund documents (credit memos) made at or after since.
type Refunds interface {
	CreditMemos(ctx context.Context, since time.Time, limit int) ([]packet.CreditMemo, bool, error)
}

// Invoices reads the invoices of the order with that number placed with that
// email (the provider checks both). Only call it for an order the buyer check
// (shop.Lookup) matched, with the asker's email.
type Invoices interface {
	InvoicesFor(ctx context.Context, orderNumber, email string) ([]packet.Invoice, error)
}

// StockLevels lists stock lines at or above a quantity, most first, with the
// product's price where the shop gives one (StockItem has no price, so the
// price comes beside it).
type StockLevels interface {
	StockAtOrAbove(ctx context.Context, atOrAbove, limit int) ([]PricedStock, bool, error)
}

// PricedStock is a stock line and its product's price, in the shop's base
// currency (Price.Currency may be empty when the shop doesn't say).
type PricedStock struct {
	packet.StockItem
	Price *packet.Money
}

// Catalog reads one page (from 1) of products in one store view ("" is the
// default view).
type Catalog interface {
	CatalogPage(ctx context.Context, storeView string, page, size int) ([]packet.CatalogProduct, bool, error)
}

// Coupons reads the shop's coupon limits by code.
type Coupons interface {
	Coupons(ctx context.Context, codes []string) ([]packet.Coupon, error)
}

// AccountAges reads when customer accounts were made, by customer id. A
// customer it can't read is left out.
type AccountAges interface {
	AccountsCreated(ctx context.Context, customerIDs []string) (map[string]time.Time, error)
}

// Carts lists carts with items that are still open and were last changed
// in [since, until): left without an order.
type Carts interface {
	CartsLeft(ctx context.Context, since, until time.Time, limit int) ([]packet.LeftCart, bool, error)
}

// as returns r as T, or ErrNotSupported.
func as[T any](r Reports) (T, error) {
	t, ok := r.(T)
	if !ok {
		return t, ErrNotSupported
	}
	return t, nil
}

// More limits.
const (
	MaxPages       = 10 // pages of orders read for one report
	MaxPickLines   = 100
	MaxShipments   = 200
	MaxMemos       = 200
	MaxCatalogRows = 3000
	MaxCatalogGaps = 200
	MaxCoupons     = 50
	MaxCarts       = 100
	MaxInvoices    = 10
)

// placedAll reads the orders placed in [since, until) page by page, up to
// MaxPages: each page starts at the last order's time, and orders already
// read are skipped. more is true when orders were left unread.
func placedAll(ctx context.Context, r Reports, since, until time.Time) ([]Order, bool, error) {
	var out []Order
	seen := map[string]bool{}
	from := since
	for page := 0; page < MaxPages; page++ {
		got, more, err := r.OrdersPlaced(ctx, from, until, MaxOrders)
		if err != nil {
			return nil, false, err
		}
		var last *time.Time
		for _, o := range got {
			if seen[o.Number] {
				continue
			}
			seen[o.Number] = true
			out = append(out, o)
			if o.PlacedAt != nil && (last == nil || o.PlacedAt.After(*last)) {
				last = o.PlacedAt
			}
		}
		if !more {
			return out, false, nil
		}
		if last == nil || !last.After(from) {
			return out, true, nil // no progress: the rest stays unread
		}
		from = *last
	}
	return out, true, nil
}

// ShippingDigest: what to pick for the open orders waiting to ship (paid or
// processing, not on hold, not failed), and the parcels sent in [since,
// until). Without a Shipping read, Shipped stays empty.
func ShippingDigest(ctx context.Context, r Reports, since, until time.Time, lookback time.Duration) (packet.ShippingDigest, error) {
	out := packet.ShippingDigest{CheckedAt: until.UTC(), Since: since.UTC(), Until: until.UTC(), ToPick: []packet.PickLine{}, Shipped: []packet.ShippedParcel{}}
	open, more, err := r.OpenOrders(ctx, until.Add(-lookback), MaxOrders)
	if err != nil {
		return out, err
	}
	out.Truncated = more
	type key struct{ sku, name string }
	pick := map[key]*packet.PickLine{}
	for _, o := range open {
		if o.Failed || o.OnHold || o.Status == packet.OrderOnHold || !(o.Paid || o.Status == packet.OrderProcessing || o.Status == packet.OrderPartlyShipped) {
			continue
		}
		lines := o.ToShip
		if lines == nil {
			if o.Status == packet.OrderPartlyShipped {
				continue // what is left is unknown
			}
			lines = o.Lines
		}
		units := 0
		for _, l := range lines {
			if l.Quantity <= 0 {
				continue
			}
			units += l.Quantity
			k := key{l.SKU, l.Name}
			if pick[k] == nil {
				pick[k] = &packet.PickLine{SKU: l.SKU, Name: l.Name}
			}
			pick[k].Quantity += l.Quantity
			pick[k].Orders++
		}
		if units == 0 {
			continue
		}
		out.ToShip++
		if o.PlacedAt != nil {
			if h := int(until.Sub(*o.PlacedAt).Hours()); h > out.OldestToShipHours {
				out.OldestToShipHours = h
			}
		}
	}
	for _, p := range pick {
		out.ToPick = append(out.ToPick, *p)
	}
	sort.Slice(out.ToPick, func(i, j int) bool {
		a, b := out.ToPick[i], out.ToPick[j]
		if a.Quantity != b.Quantity {
			return a.Quantity > b.Quantity
		}
		return a.Name < b.Name
	})
	if len(out.ToPick) > MaxPickLines {
		out.ToPick, out.Truncated = out.ToPick[:MaxPickLines], true
	}
	sh, err := as[Shipping](r)
	if err != nil {
		return out, nil
	}
	parcels, more, err := sh.Shipments(ctx, since, until, MaxShipments)
	if err != nil {
		return out, err
	}
	out.Truncated = out.Truncated || more
	for _, p := range parcels {
		if p.Carriers == nil {
			p.Carriers = []string{}
		}
		if !p.Tracked {
			out.Untracked++
		}
		out.Shipped = append(out.Shipped, p)
	}
	sort.SliceStable(out.Shipped, func(i, j int) bool { return before(out.Shipped[i].ShippedAt, out.Shipped[j].ShippedAt) })
	return out, nil
}

// RefundsToMake: returns received (or approved) in the lookback whose order
// has no refund document made on or after the return was requested; refund
// documents still open; and those made in [since, until). A shop without
// refund documents is ErrNotSupported; one without returns gives
// ReturnsSupported false.
func RefundsToMake(ctx context.Context, r Reports, since, until time.Time, lookback time.Duration) (packet.RefundsToMake, error) {
	out := packet.RefundsToMake{CheckedAt: until.UTC(), Since: since.UTC(), Until: until.UTC(), ToRefund: []packet.ShopReturn{},
		OpenMemos: []packet.CreditMemo{}, Made: []packet.CreditMemo{}, MadeTotals: []packet.Money{}}
	rf, err := as[Refunds](r)
	if err != nil {
		return out, err
	}
	from := until.Add(-lookback)
	if since.Before(from) {
		from = since
	}
	memos, more, err := rf.CreditMemos(ctx, from, MaxMemos)
	if err != nil {
		return out, err
	}
	out.Truncated = more
	byOrder := map[string][]packet.CreditMemo{}
	totals := map[string]*big.Rat{}
	for _, m := range memos {
		byOrder[m.OrderNumber] = append(byOrder[m.OrderNumber], m)
		if m.Status == packet.MemoOpen {
			out.OpenMemos = append(out.OpenMemos, m)
		}
		if m.CreatedAt != nil && !m.CreatedAt.Before(since) && m.CreatedAt.Before(until) {
			out.Made = append(out.Made, m)
			if m.Status != packet.MemoCancelled && m.Total != nil {
				add(totals, *m.Total)
			}
		}
	}
	out.MadeTotals = moneyList(totals)
	returns, more, err := r.Returns(ctx, from, MaxReturns)
	switch {
	case errors.Is(err, ErrNotSupported):
		return out, nil
	case err != nil:
		return out, err
	}
	out.ReturnsSupported = true
	out.Truncated = out.Truncated || more
	for _, rt := range returns {
		if rt.Status != packet.ReturnReceived && rt.Status != packet.ReturnCompleted {
			continue
		}
		covered := false
		for _, m := range byOrder[rt.OrderNumber] {
			if m.Status != packet.MemoCancelled && (rt.RequestedAt == nil || m.CreatedAt == nil || !m.CreatedAt.Before(*rt.RequestedAt)) {
				covered = true
			}
		}
		if !covered {
			rt.CustomerText = ""
			out.ToRefund = append(out.ToRefund, rt)
		}
	}
	sort.SliceStable(out.ToRefund, func(i, j int) bool { return before(out.ToRefund[i].RequestedAt, out.ToRefund[j].RequestedAt) })
	return out, nil
}

// InvoiceLookup runs the buyer check (shop.Lookup) and reads the invoices of
// the orders it matched, never of any other order.
func InvoiceLookup(ctx context.Context, s shop.Shop, req packet.OrderLookupRequested) (packet.InvoiceLookup, error) {
	inv, ok := s.(Invoices)
	if !ok {
		return packet.InvoiceLookup{}, ErrNotSupported
	}
	look, err := shop.Lookup(ctx, s, req, 5)
	if err != nil {
		return packet.InvoiceLookup{}, err
	}
	out := packet.InvoiceLookup{Match: look.Match, LookedUpBy: look.LookedUpBy, OrderNumber: look.OrderNumber, Invoices: []packet.Invoice{}, NotInvoiced: []string{}}
	if look.Match != packet.OrderMatch {
		return out, nil
	}
	for _, o := range look.Orders {
		got, err := inv.InvoicesFor(ctx, o.Number, shop.NormalizeEmail(req.Email))
		if err != nil {
			return packet.InvoiceLookup{}, err
		}
		if len(got) == 0 {
			out.NotInvoiced = append(out.NotInvoiced, o.Number)
		}
		for _, in := range got {
			if in.OrderNumber != o.Number {
				continue // never another order's invoice
			}
			if in.Lines == nil {
				in.Lines = []packet.InvoiceLine{}
			}
			out.Invoices = append(out.Invoices, in)
			if len(out.Invoices) == MaxInvoices {
				return out, nil
			}
		}
	}
	return out, nil
}

// SlowRules say which stock counts as slow.
type SlowRules struct {
	AtOrAbove int // on hand at least this many
	MaxSold   int // and sold at most this many in the period
	MaxItems  int
}

// SlowMovers: stock lines with at least AtOrAbove on hand that sold at most
// MaxSold units in [since, until), highest value first.
func SlowMovers(ctx context.Context, r Reports, rules SlowRules, since, until time.Time) (packet.SlowMovers, error) {
	out := packet.SlowMovers{CheckedAt: until.UTC(), Since: since.UTC(), Until: until.UTC(), Items: []packet.SlowMover{}}
	sl, err := as[StockLevels](r)
	if err != nil {
		return out, err
	}
	if rules.MaxItems < 1 || rules.MaxItems > MaxItems {
		rules.MaxItems = MaxItems
	}
	stock, more, err := sl.StockAtOrAbove(ctx, rules.AtOrAbove, 300)
	if err != nil {
		return out, err
	}
	out.Checked, out.Truncated = len(stock), more
	orders, more, err := placedAll(ctx, r, since, until)
	if err != nil {
		return out, err
	}
	out.SalesTruncated = more
	sold := map[string]int{}
	for _, o := range orders {
		if !valid(o) {
			continue
		}
		for _, l := range o.Lines {
			sold[l.SKU] += l.Quantity
		}
	}
	type row struct {
		m     packet.SlowMover
		value *big.Rat
	}
	var rows []row
	for _, s := range stock {
		n := sold[s.SKU]
		if s.Quantity < rules.AtOrAbove || n > rules.MaxSold {
			continue
		}
		rw := row{m: packet.SlowMover{SKU: s.SKU, Name: s.Name, Variant: s.Variant, Quantity: s.Quantity, Sold: n}}
		if s.Price != nil {
			if p, ok := new(big.Rat).SetString(s.Price.Amount); ok {
				rw.value = p.Mul(p, new(big.Rat).SetInt64(int64(s.Quantity)))
				rw.m.Value = &packet.Money{Amount: rw.value.FloatString(2), Currency: s.Price.Currency}
			}
		}
		rows = append(rows, rw)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch {
		case a.value != nil && b.value != nil && a.value.Cmp(b.value) != 0:
			return a.value.Cmp(b.value) > 0
		case (a.value == nil) != (b.value == nil):
			return a.value != nil
		}
		return a.m.Quantity > b.m.Quantity
	})
	for i, rw := range rows {
		if i == rules.MaxItems {
			out.Truncated = true
			break
		}
		out.Items = append(out.Items, rw.m)
	}
	return out, nil
}

// GapRules say what every product must have. Only enabled products that
// are visible in the catalog or search are checked, unless All.
type GapRules struct {
	Require             []string // packet.Gap* codes
	MinDescriptionChars int      // a shorter description counts as missing
	All                 bool
	MaxProducts         int // rows read per store view
}

// CatalogGaps checks each store view's products ("" is the default view)
// against the rules.
func CatalogGaps(ctx context.Context, r Reports, rules GapRules, views []string, now time.Time) (packet.CatalogGaps, error) {
	out := packet.CatalogGaps{CheckedAt: now.UTC(), StoreViews: []string{}, Products: []packet.CatalogGap{}, ByField: map[string]int{}}
	cat, err := as[Catalog](r)
	if err != nil {
		return out, err
	}
	if len(views) == 0 {
		views = []string{""}
	}
	max := rules.MaxProducts
	if max < 1 || max > MaxCatalogRows {
		max = MaxCatalogRows
	}
	const size = 300
	for _, v := range views {
		out.StoreViews = append(out.StoreViews, v)
		read := 0
		for page := 1; read < max; page++ {
			got, more, err := cat.CatalogPage(ctx, v, page, size)
			if err != nil {
				return out, err
			}
			for _, p := range got {
				if read == max {
					out.Truncated = true
					break
				}
				read++
				if !rules.All && (!p.Enabled || !p.Visible) {
					continue
				}
				out.Checked++
				miss := missing(p, rules)
				if len(miss) == 0 {
					continue
				}
				for _, m := range miss {
					out.ByField[m]++
				}
				if len(out.Products) < MaxCatalogGaps {
					out.Products = append(out.Products, packet.CatalogGap{SKU: p.SKU, Name: p.Name, StoreView: first(p.StoreView, v), Missing: miss})
				} else {
					out.Truncated = true
				}
			}
			if !more || len(got) == 0 {
				break
			}
			if read == max {
				out.Truncated = true
			}
		}
	}
	return out, nil
}

func missing(p packet.CatalogProduct, rules GapRules) []string {
	var out []string
	for _, f := range rules.Require {
		gap := false
		switch f {
		case packet.GapDescription:
			gap = p.DescriptionChars == 0 || p.DescriptionChars < rules.MinDescriptionChars
		case packet.GapShortDescription:
			gap = p.ShortDescChars == 0
		case packet.GapImage:
			gap = p.Images == 0
		case packet.GapWeight:
			gap = p.Physical && !p.HasWeight
		case packet.GapPrice:
			gap = !p.HasPrice
		case packet.GapMetaTitle:
			gap = !p.HasMetaTitle
		case packet.GapMetaDescription:
			gap = !p.HasMetaDesc
		}
		if gap {
			out = append(out, f)
		}
	}
	return out
}

// CouponRules say when a coupon's use is flagged. Zero turns a rule off.
type CouponRules struct {
	MaxUses            int // orders with the coupon in the period
	NewAccountDays     int // an account made this many days or less before the order is new
	MaxNewAccounts     int // flag at this many orders by new accounts
	MaxDiscountPercent int // discount over subtotal
	MaxGuestOrders     int // flag at this many orders without an account
	NearLimitPercent   int // flag when times used reaches this share of the usage limit
}

// CouponCheck reads the orders placed in [since, until), groups those with
// a coupon by code, and flags the uses the rules name. The shop's coupon
// limits and account ages are read when it offers them.
func CouponCheck(ctx context.Context, r Reports, rules CouponRules, since, until time.Time) (packet.CouponReport, error) {
	out := packet.CouponReport{CheckedAt: until.UTC(), Since: since.UTC(), Until: until.UTC(), Coupons: []packet.CouponUse{}}
	orders, more, err := placedAll(ctx, r, since, until)
	if err != nil {
		return out, err
	}
	out.Orders, out.Truncated = len(orders), more
	type acc struct {
		use       packet.CouponUse
		discounts map[string]*big.Rat
		customers map[string]time.Time // customer id -> order time (first)
	}
	byCode := map[string]*acc{}
	var codes []string
	for _, o := range orders {
		code := strings.TrimSpace(o.Coupon)
		if code == "" || o.Status == packet.OrderCancelled || o.Failed {
			continue
		}
		out.WithCoupon++
		k := strings.ToLower(code)
		a := byCode[k]
		if a == nil {
			a = &acc{use: packet.CouponUse{Code: code}, discounts: map[string]*big.Rat{}, customers: map[string]time.Time{}}
			byCode[k] = a
			codes = append(codes, code)
		}
		a.use.Orders++
		if o.Guest || o.CustomerID == "" {
			a.use.Guests++
		} else if o.PlacedAt != nil {
			if t, ok := a.customers[o.CustomerID]; !ok || o.PlacedAt.Before(t) {
				a.customers[o.CustomerID] = *o.PlacedAt
			}
		}
		if o.Discount != nil {
			add(a.discounts, *o.Discount)
			if o.Subtotal != nil {
				d, ok1 := new(big.Rat).SetString(o.Discount.Amount)
				s, ok2 := new(big.Rat).SetString(o.Subtotal.Amount)
				if ok1 && ok2 && s.Sign() > 0 {
					pct, _ := new(big.Rat).Quo(new(big.Rat).Mul(d.Abs(d), big.NewRat(100, 1)), s).Float64()
					if p := int(pct + 0.5); p > a.use.TopDiscountPercent {
						a.use.TopDiscountPercent = p
					}
				}
			}
		}
	}
	if len(codes) > MaxCoupons {
		sort.SliceStable(codes, func(i, j int) bool {
			return byCode[strings.ToLower(codes[i])].use.Orders > byCode[strings.ToLower(codes[j])].use.Orders
		})
		codes, out.Truncated = codes[:MaxCoupons], true
	}
	if cp, err := as[Coupons](r); err == nil && len(codes) > 0 {
		limits, err := cp.Coupons(ctx, codes)
		if err != nil {
			return out, err
		}
		out.LimitsKnown = true
		for _, c := range limits {
			if a := byCode[strings.ToLower(c.Code)]; a != nil {
				a.use.Rule, a.use.UsageLimit, a.use.TimesUsed = c.Rule, c.UsageLimit, c.TimesUsed
			}
		}
	}
	if ages, err := as[AccountAges](r); err == nil && rules.NewAccountDays > 0 {
		var ids []string
		for _, c := range codes {
			for id := range byCode[strings.ToLower(c)].customers {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		if len(ids) > 0 {
			made, err := ages.AccountsCreated(ctx, ids)
			if err != nil {
				return out, err
			}
			window := time.Duration(rules.NewAccountDays) * 24 * time.Hour
			for _, c := range codes {
				a := byCode[strings.ToLower(c)]
				for id, at := range a.customers {
					if m, ok := made[id]; ok && at.Sub(m) <= window {
						a.use.NewAccounts++
					}
				}
			}
		}
	}
	for _, c := range codes {
		a := byCode[strings.ToLower(c)]
		u := a.use
		u.Discounts = moneyList(a.discounts)
		u.Reasons = []string{}
		if rules.MaxUses > 0 && u.Orders > rules.MaxUses {
			u.Reasons = append(u.Reasons, packet.CouponManyUses)
		}
		if rules.MaxNewAccounts > 0 && u.NewAccounts >= rules.MaxNewAccounts {
			u.Reasons = append(u.Reasons, packet.CouponNewAccounts)
		}
		if rules.MaxDiscountPercent > 0 && u.TopDiscountPercent > rules.MaxDiscountPercent {
			u.Reasons = append(u.Reasons, packet.CouponBigDiscount)
		}
		if rules.MaxGuestOrders > 0 && u.Guests >= rules.MaxGuestOrders {
			u.Reasons = append(u.Reasons, packet.CouponGuestRepeats)
		}
		if u.UsageLimit > 0 {
			switch {
			case u.TimesUsed > u.UsageLimit:
				u.Reasons = append(u.Reasons, packet.CouponOverLimit)
			case rules.NearLimitPercent > 0 && u.TimesUsed*100 >= u.UsageLimit*rules.NearLimitPercent:
				u.Reasons = append(u.Reasons, packet.CouponNearLimit)
			}
		}
		if len(u.Reasons) > 0 {
			out.Flagged++
		}
		out.Coupons = append(out.Coupons, u)
	}
	sort.SliceStable(out.Coupons, func(i, j int) bool {
		a, b := out.Coupons[i], out.Coupons[j]
		if (len(a.Reasons) > 0) != (len(b.Reasons) > 0) {
			return len(a.Reasons) > 0
		}
		if a.Orders != b.Orders {
			return a.Orders > b.Orders
		}
		return a.Code < b.Code
	})
	return out, nil
}

// CartsLeftBehind: carts left in [since, until) with at least minValue (in
// any currency; "" or "0" keeps all), highest value first.
func CartsLeftBehind(ctx context.Context, r Reports, since, until time.Time, minValue string, maxCarts int) (packet.CartsLeft, error) {
	out := packet.CartsLeft{CheckedAt: until.UTC(), Since: since.UTC(), Until: until.UTC(), Totals: []packet.Money{}, Carts: []packet.LeftCart{}, TopItems: []packet.SalesLine{}}
	cs, err := as[Carts](r)
	if err != nil {
		return out, err
	}
	if maxCarts < 1 || maxCarts > MaxCarts {
		maxCarts = MaxCarts
	}
	min := new(big.Rat)
	if minValue != "" {
		if v, ok := new(big.Rat).SetString(minValue); ok {
			min = v
		}
	}
	got, more, err := cs.CartsLeft(ctx, since, until, 300)
	if err != nil {
		return out, err
	}
	out.Truncated = more
	totals := map[string]*big.Rat{}
	type key struct{ sku, name string }
	items := map[key]int{}
	type row struct {
		c packet.LeftCart
		v *big.Rat
	}
	var rows []row
	for _, c := range got {
		v := new(big.Rat)
		if c.Value != nil {
			if x, ok := new(big.Rat).SetString(c.Value.Amount); ok {
				v = x
			}
		}
		if c.Items == 0 || v.Cmp(min) < 0 {
			continue
		}
		out.Count++
		if c.Registered {
			out.Registered++
		}
		if c.Value != nil {
			add(totals, *c.Value)
		}
		for _, l := range c.Lines {
			items[key{l.SKU, l.Name}] += l.Quantity
		}
		if c.Lines == nil {
			c.Lines = []packet.SalesLine{}
		}
		rows = append(rows, row{c, v})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].v.Cmp(rows[j].v) > 0 })
	for i, rw := range rows {
		if i == maxCarts {
			out.Truncated = true
			break
		}
		out.Carts = append(out.Carts, rw.c)
	}
	out.Totals = moneyList(totals)
	for k, q := range items {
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

// PaceRules say when the order count is unusual.
type PaceRules struct {
	Window      time.Duration // the window compared, ending now
	Weeks       int           // past weeks compared
	MinUsual    int           // below this usual count nothing is judged
	SpikeFactor int           // spike at this many times the usual (0: off)
	LowPercent  int           // low at or below this share of the usual (0: off)
}

// Pace counts the orders placed in the window ending at until and in the
// same window on the same weekday in each past week. The usual is the
// median of the past counts.
func Pace(ctx context.Context, r Reports, rules PaceRules, until time.Time) (packet.OrderPace, error) {
	since := until.Add(-rules.Window)
	out := packet.OrderPace{CheckedAt: until.UTC(), Since: since.UTC(), Until: until.UTC(), Past: []int{}, Signal: packet.PaceNormal}
	count := func(from, to time.Time) (int, error) {
		got, more, err := r.OrdersPlaced(ctx, from, to, MaxOrders)
		if err != nil {
			return 0, err
		}
		out.Truncated = out.Truncated || more
		return len(got), nil
	}
	n, err := count(since, until)
	if err != nil {
		return out, err
	}
	out.Orders = n
	for w := 1; w <= rules.Weeks; w++ {
		back := time.Duration(w) * 7 * 24 * time.Hour
		c, err := count(since.Add(-back), until.Add(-back))
		if err != nil {
			return out, err
		}
		out.Past = append(out.Past, c)
	}
	s := append([]int(nil), out.Past...)
	sort.Ints(s)
	if len(s) > 0 {
		out.Usual = s[len(s)/2]
		if len(s)%2 == 0 {
			out.Usual = (s[len(s)/2-1] + s[len(s)/2]) / 2
		}
	}
	switch {
	case out.Usual < rules.MinUsual || out.Usual == 0:
		out.Signal = packet.PaceTooFew
		if rules.SpikeFactor > 0 && rules.MinUsual > 0 && n >= rules.SpikeFactor*rules.MinUsual {
			out.Signal = packet.PaceSpike
		}
	case n == 0:
		out.Signal = packet.PaceStopped
	case rules.SpikeFactor > 0 && n >= rules.SpikeFactor*out.Usual:
		out.Signal = packet.PaceSpike
	case rules.LowPercent > 0 && n*100 <= out.Usual*rules.LowPercent:
		out.Signal = packet.PaceLow
	}
	return out, nil
}

func add(totals map[string]*big.Rat, m packet.Money) {
	v, ok := new(big.Rat).SetString(m.Amount)
	if !ok {
		return
	}
	if totals[m.Currency] == nil {
		totals[m.Currency] = new(big.Rat)
	}
	totals[m.Currency].Add(totals[m.Currency], v.Abs(v))
}

func moneyList(totals map[string]*big.Rat) []packet.Money {
	curs := make([]string, 0, len(totals))
	for c := range totals {
		curs = append(curs, c)
	}
	sort.Strings(curs)
	out := make([]packet.Money, 0, len(curs))
	for _, c := range curs {
		out = append(out, packet.Money{Amount: totals[c].FloatString(2), Currency: c})
	}
	return out
}

func first(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
