package magento

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
	"github.com/flowdsl/integrations/shopops"
)

// More of the owner's reads (shopops more.go), wave 2 of docs/16 in
// UseCoded/coded. Every one is a GET; routes, resources and field names are
// from magento/magento2 2.4-develop's webapi.xml and Api/Data interfaces
// (read 2026-12-12):
//
//   - Shipments: GET /V1/shipments (Magento_Sales::shipment).
//   - CreditMemos: GET /V1/creditmemos (Magento_Sales::sales_creditmemo).
//   - InvoicesFor: GET /V1/invoices (Magento_Sales::sales_invoice). No REST
//     route gives an invoice's PDF.
//   - StockAtOrAbove: source items, or the single stock, and product prices
//     (as LowStock).
//   - CatalogPage: GET /rest/<store code>/V1/products
//     (Magento_Catalog::products); the store code in the address scopes the
//     values to that store view.
//   - Coupons: GET /V1/coupons/search and /V1/salesRules/search
//     (Magento_SalesRule::quote).
//   - AccountsCreated: GET /V1/customers/search (Magento_Customer::customer).
//   - CartsLeft: GET /V1/carts/search (Magento_Cart::manage). Carts carry no
//     totals; a cart's value is its items' price times quantity.
//
// Resource names for these reads.
const (
	ResInvoices    = "Magento_Sales::sales_invoice"
	ResCreditMemos = "Magento_Sales::sales_creditmemo"
	ResCarts       = "Magento_Cart::manage"
	ResSalesRules  = "Magento_SalesRule::quote"
)

var (
	_ shopops.Shipping    = (*Client)(nil)
	_ shopops.Refunds     = (*Client)(nil)
	_ shopops.Invoices    = (*Client)(nil)
	_ shopops.StockLevels = (*Client)(nil)
	_ shopops.Catalog     = (*Client)(nil)
	_ shopops.Coupons     = (*Client)(nil)
	_ shopops.AccountAges = (*Client)(nil)
	_ shopops.Carts       = (*Client)(nil)
)

func truthy(raw json.RawMessage) bool {
	switch strings.Trim(string(raw), `"`) {
	case "1", "true":
		return true
	}
	return false
}

func pageSize(limit int) int {
	if limit < 1 || limit > MaxPageSize {
		return MaxPageSize
	}
	return limit
}

// orderNumbers maps order entity ids to their numbers (increment ids).
func (c *Client) orderNumbers(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	var want []string
	seen := map[string]bool{}
	for _, id := range ids {
		if _, err := strconv.ParseUint(id, 10, 63); err == nil && !seen[id] {
			seen[id] = true
			want = append(want, id)
		}
	}
	for len(want) > 0 {
		n := min(len(want), 100)
		var list mList[struct {
			EntityID    json.Number `json:"entity_id"`
			IncrementID string      `json:"increment_id"`
		}]
		q := search{groups: [][]filter{{{"entity_id", strings.Join(want[:n], ","), "in"}}}, pageSize: n}.values()
		q.Set("fields", "items[entity_id,increment_id],total_count")
		if err := c.get(ctx, "/orders", q, &list); err != nil {
			return nil, err
		}
		for _, o := range list.Items {
			out[o.EntityID.String()] = o.IncrementID
		}
		want = want[n:]
	}
	return out, nil
}

type mShipItem struct {
	Qty          json.Number `json:"qty"`
	OrderItemID  json.Number `json:"order_item_id"`
	ParentItemID json.Number `json:"parent_id"`
}

type mOwnerShipment struct {
	EntityID    json.Number `json:"entity_id"`
	IncrementID string      `json:"increment_id"`
	OrderID     json.Number `json:"order_id"`
	CreatedAt   string      `json:"created_at"`
	TotalQty    json.Number `json:"total_qty"`
	Items       []mShipItem `json:"items"`
	Tracks      []mTrack    `json:"tracks"`
}

// Shipments (shopops.Shipping): parcels created in [since, until).
func (c *Client) Shipments(ctx context.Context, since, until time.Time, limit int) ([]packet.ShippedParcel, bool, error) {
	var list mList[mOwnerShipment]
	q := search{groups: [][]filter{{{"created_at", magentoTime(since), "gteq"}}, {{"created_at", magentoTime(until), "lt"}}}, sort: "created_at", pageSize: pageSize(limit)}.values()
	if err := c.get(ctx, "/shipments", q, &list); err != nil {
		return nil, false, err
	}
	ids := make([]string, 0, len(list.Items))
	for _, s := range list.Items {
		ids = append(ids, s.OrderID.String())
	}
	numbers, err := c.orderNumbers(ctx, ids)
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.ShippedParcel, 0, len(list.Items))
	for _, s := range list.Items {
		p := packet.ShippedParcel{ID: first(s.IncrementID, s.EntityID.String()), OrderNumber: numbers[s.OrderID.String()], ShippedAt: parseTime(s.CreatedAt), Carriers: []string{}}
		seen := map[string]bool{}
		for _, t := range s.Tracks {
			if strings.TrimSpace(t.TrackNumber) != "" {
				p.Tracked = true
			}
			if name := first(t.Title, t.CarrierCode); name != "" && !seen[name] {
				seen[name] = true
				p.Carriers = append(p.Carriers, name)
			}
		}
		units := num(s.TotalQty)
		if units == 0 {
			for _, it := range s.Items {
				units += num(it.Qty)
			}
		}
		p.Items = int(units)
		out = append(out, p)
	}
	return out, list.TotalCount > len(list.Items), nil
}

type mMemo struct {
	EntityID          json.Number `json:"entity_id"`
	IncrementID       string      `json:"increment_id"`
	OrderID           json.Number `json:"order_id"`
	CreatedAt         string      `json:"created_at"`
	State             json.Number `json:"state"` // 1 open, 2 refunded, 3 cancelled
	GrandTotal        json.Number `json:"grand_total"`
	OrderCurrencyCode string      `json:"order_currency_code"`
}

// CreditMemos (shopops.Refunds): credit memos created at or after since,
// oldest first.
func (c *Client) CreditMemos(ctx context.Context, since time.Time, limit int) ([]packet.CreditMemo, bool, error) {
	var list mList[mMemo]
	q := search{groups: [][]filter{{{"created_at", magentoTime(since), "gteq"}}}, sort: "created_at", pageSize: pageSize(limit)}.values()
	if err := c.get(ctx, "/creditmemos", q, &list); err != nil {
		return nil, false, err
	}
	ids := make([]string, 0, len(list.Items))
	for _, m := range list.Items {
		ids = append(ids, m.OrderID.String())
	}
	numbers, err := c.orderNumbers(ctx, ids)
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.CreditMemo, 0, len(list.Items))
	for _, m := range list.Items {
		cm := packet.CreditMemo{ID: first(m.IncrementID, m.EntityID.String()), OrderNumber: numbers[m.OrderID.String()], CreatedAt: parseTime(m.CreatedAt), Status: memoStatus(m.State.String())}
		if t := m.GrandTotal.String(); t != "" {
			cm.Total = &packet.Money{Amount: t, Currency: strings.ToUpper(m.OrderCurrencyCode)}
		}
		out = append(out, cm)
	}
	return out, list.TotalCount > len(list.Items), nil
}

// memoStatus maps Sales/Model/Order/Creditmemo.php's STATE_* values.
func memoStatus(s string) string {
	switch s {
	case "1":
		return packet.MemoOpen
	case "2":
		return packet.MemoRefunded
	case "3":
		return packet.MemoCancelled
	}
	return packet.MemoUnknown
}

type mInvoice struct {
	EntityID          json.Number `json:"entity_id"`
	IncrementID       string      `json:"increment_id"`
	OrderID           json.Number `json:"order_id"`
	CreatedAt         string      `json:"created_at"`
	State             json.Number `json:"state"` // 1 open, 2 paid, 3 cancelled
	GrandTotal        json.Number `json:"grand_total"`
	Subtotal          json.Number `json:"subtotal"`
	TaxAmount         json.Number `json:"tax_amount"`
	ShippingAmount    json.Number `json:"shipping_amount"`
	DiscountAmount    json.Number `json:"discount_amount"`
	OrderCurrencyCode string      `json:"order_currency_code"`
	Items             []struct {
		SKU          string      `json:"sku"`
		Name         string      `json:"name"`
		Qty          json.Number `json:"qty"`
		Price        json.Number `json:"price"`
		RowTotal     json.Number `json:"row_total"`
		ParentItemID json.Number `json:"parent_id"`
		OrderItemID  json.Number `json:"order_item_id"`
	} `json:"items"`
}

// InvoicesFor (shopops.Invoices): the invoices of the order with that
// number placed with that email. Several store views can share a number,
// so the order is found by both, and its email is checked again here.
func (c *Client) InvoicesFor(ctx context.Context, orderNumber, email string) ([]packet.Invoice, error) {
	email = shop.NormalizeEmail(email)
	if email == "" || strings.TrimSpace(orderNumber) == "" {
		return nil, shop.ErrBadEmail
	}
	var orders mList[mOrder]
	q := search{groups: [][]filter{{{"increment_id", orderNumber, "eq"}}, {{"customer_email", email, "eq"}}}, pageSize: 10}.values()
	if err := c.get(ctx, "/orders", q, &orders); err != nil {
		return nil, err
	}
	var ids []string
	for _, o := range orders.Items {
		if o.IncrementID == orderNumber && shop.NormalizeEmail(o.CustomerEmail) == email {
			ids = append(ids, o.EntityID.String())
		}
	}
	if len(ids) == 0 {
		return []packet.Invoice{}, nil
	}
	var list mList[mInvoice]
	q = search{groups: [][]filter{{{"order_id", strings.Join(ids, ","), "in"}}}, sort: "created_at", pageSize: shopops.MaxInvoices}.values()
	if err := c.get(ctx, "/invoices", q, &list); err != nil {
		return nil, err
	}
	out := make([]packet.Invoice, 0, len(list.Items))
	for _, m := range list.Items {
		in := packet.Invoice{
			Number: first(m.IncrementID, m.EntityID.String()), OrderNumber: orderNumber, CreatedAt: parseTime(m.CreatedAt),
			Status: invoiceStatus(m.State.String()), Currency: strings.ToUpper(m.OrderCurrencyCode),
			Subtotal: m.Subtotal.String(), Tax: m.TaxAmount.String(), Shipping: m.ShippingAmount.String(),
			Discount: strings.TrimPrefix(m.DiscountAmount.String(), "-"), Total: m.GrandTotal.String(), Lines: []packet.InvoiceLine{},
		}
		if num(m.DiscountAmount) == 0 {
			in.Discount = ""
		}
		for _, it := range m.Items {
			if p := it.ParentItemID.String(); num(it.Price) == 0 && num(it.RowTotal) == 0 && p != "" {
				continue // a configurable's child line, priced on its parent
			}
			in.Lines = append(in.Lines, packet.InvoiceLine{SKU: it.SKU, Name: it.Name, Quantity: int(num(it.Qty)), Price: it.Price.String(), Total: it.RowTotal.String()})
		}
		out = append(out, in)
	}
	return out, nil
}

// invoiceStatus maps Sales/Model/Order/Invoice.php's STATE_* values.
func invoiceStatus(s string) string {
	switch s {
	case "1":
		return packet.InvoiceOpen
	case "2":
		return packet.InvoicePaid
	case "3":
		return packet.InvoiceCancelled
	}
	return packet.InvoiceUnknown
}

// StockAtOrAbove (shopops.StockLevels): stock lines with at least atOrAbove
// on hand, most first, with names and base prices from the products read.
//   - Stock per source: source items with quantity at or above.
//   - Single stock: Magento has no "at or above" route, so the low-stock
//     route is asked for everything at or below a very large quantity and
//     filtered here (one page of MaxPageSize; more is truncated).
func (c *Client) StockAtOrAbove(ctx context.Context, atOrAbove, limit int) ([]shopops.PricedStock, bool, error) {
	ps := pageSize(limit)
	var lines []StockLine
	truncated := false
	var src mList[mSourceItem]
	q := search{groups: [][]filter{{{"quantity", strconv.Itoa(atOrAbove), "gteq"}}}, sort: "quantity", desc: true, pageSize: ps}.values()
	err := c.get(ctx, "/inventory/source-items", q, &src)
	var me *Error
	switch {
	case err == nil:
		for _, it := range src.Items {
			lines = append(lines, StockLine{SKU: it.SKU, Quantity: num(it.Quantity), Source: it.SourceCode})
		}
		truncated = src.TotalCount > len(src.Items)
	case errors.As(err, &me) && me.NotFound():
		var out StockLevels
		if err := c.singleStock(ctx, StockOptions{}, strconv.Itoa(math.MaxInt32), MaxPageSize, &out); err != nil {
			return nil, false, err
		}
		for _, it := range out.Items {
			if it.Quantity >= float64(atOrAbove) {
				lines = append(lines, it)
			}
		}
		sort.SliceStable(lines, func(i, j int) bool { return lines[i].Quantity > lines[j].Quantity })
		truncated = out.Truncated
		if len(lines) > ps {
			lines, truncated = lines[:ps], true
		}
	default:
		return nil, false, err
	}
	prices, err := c.prices(ctx, lines)
	if err != nil && !errors.Is(err, ErrNotAllowed) {
		return nil, false, err
	}
	out := make([]shopops.PricedStock, 0, len(lines))
	for _, l := range lines {
		p := prices[l.SKU]
		s := shopops.PricedStock{StockItem: packet.StockItem{SKU: l.SKU, Name: first(p.Name, l.SKU), Quantity: int(math.Floor(l.Quantity)), Threshold: atOrAbove}}
		if l.Source != "" && l.Source != "default" {
			s.Variant = "source " + l.Source
		}
		if p.Price.String() != "" {
			s.Price = &packet.Money{Amount: p.Price.String()} // the base currency, not named by the product read
		}
		out = append(out, s)
	}
	return out, truncated, nil
}

type mPriced struct {
	SKU   string      `json:"sku"`
	Name  string      `json:"name"`
	Price json.Number `json:"price"`
}

func (c *Client) prices(ctx context.Context, lines []StockLine) (map[string]mPriced, error) {
	out := map[string]mPriced{}
	var skus []string
	seen := map[string]bool{}
	for _, l := range lines {
		if !seen[l.SKU] && !strings.ContainsAny(l.SKU, ",%") {
			seen[l.SKU] = true
			skus = append(skus, l.SKU)
		}
	}
	for len(skus) > 0 {
		n := min(len(skus), 100)
		var list mList[mPriced]
		q := search{groups: [][]filter{{{"sku", strings.Join(skus[:n], ","), "in"}}}, pageSize: n}.values()
		if err := c.get(ctx, "/products", q, &list); err != nil {
			return out, err
		}
		for _, p := range list.Items {
			out[p.SKU] = p
		}
		skus = skus[n:]
	}
	return out, nil
}

type mCatalogProduct struct {
	SKU        string          `json:"sku"`
	Name       string          `json:"name"`
	Price      json.Number     `json:"price"`
	Status     json.Number     `json:"status"`     // 1 enabled, 2 disabled
	Visibility json.Number     `json:"visibility"` // 1 not visible, 2 catalog, 3 search, 4 both
	TypeID     string          `json:"type_id"`
	Weight     json.Number     `json:"weight"`
	Media      []mMedia        `json:"media_gallery_entries"`
	Attributes []mAttribute    `json:"custom_attributes"`
	Extension  json.RawMessage `json:"extension_attributes"`
}

type mMedia struct {
	MediaType string          `json:"media_type"`
	Disabled  json.RawMessage `json:"disabled"`
}

// CatalogPage (shopops.Catalog): one page of products as the store view
// sees them; "" reads the connection's own view. Only what a gap check
// needs is kept: lengths and presence, never the texts.
func (c *Client) CatalogPage(ctx context.Context, storeView string, page, size int) ([]packet.CatalogProduct, bool, error) {
	if storeView != "" && !storeCodeRE.MatchString(storeView) {
		return nil, false, fmt.Errorf("%w: store code %q", ErrBadAddress, storeView)
	}
	code := first(storeView, c.acct.StoreCode)
	var list mList[mCatalogProduct]
	q := search{sort: "entity_id", pageSize: pageSize(size), page: page}.values()
	q.Set("fields", "items[sku,name,price,status,visibility,type_id,weight,media_gallery_entries[media_type,disabled],custom_attributes],total_count")
	if err := c.getIn(ctx, code, "/products", q, &list); err != nil {
		return nil, false, err
	}
	out := make([]packet.CatalogProduct, 0, len(list.Items))
	for _, m := range list.Items {
		p := packet.CatalogProduct{SKU: m.SKU, Name: m.Name, StoreView: code}
		p.Enabled = m.Status.String() == "1"
		v := m.Visibility.String()
		p.Visible = v == "2" || v == "3" || v == "4"
		p.Physical = m.TypeID == "simple" || m.TypeID == "configurable" || m.TypeID == "bundle" || m.TypeID == ""
		p.HasWeight = num(m.Weight) > 0
		p.HasPrice = m.Price.String() != "" && (num(m.Price) > 0 || m.TypeID == "configurable" || m.TypeID == "bundle" || m.TypeID == "grouped")
		for _, im := range m.Media {
			if (im.MediaType == "image" || im.MediaType == "") && !truthy(im.Disabled) {
				p.Images++
			}
		}
		for _, a := range m.Attributes {
			s, _ := a.Value.(string)
			n := len([]rune(strings.TrimSpace(stripTags(s))))
			switch a.Code {
			case "description":
				p.DescriptionChars = n
			case "short_description":
				p.ShortDescChars = n
			case "meta_title":
				p.HasMetaTitle = n > 0
			case "meta_description":
				p.HasMetaDesc = n > 0
			}
		}
		out = append(out, p)
	}
	return out, list.TotalCount > pageSize(size)*max(page, 1), nil
}

// stripTags drops HTML tags, so a description that is only markup counts
// as empty.
func stripTags(s string) string {
	var b strings.Builder
	in := false
	for _, r := range s {
		switch {
		case r == '<':
			in = true
		case r == '>':
			in = false
		case !in:
			b.WriteRune(r)
		}
	}
	return strings.ReplaceAll(b.String(), "&nbsp;", " ")
}

type mCoupon struct {
	Code       string      `json:"code"`
	RuleID     json.Number `json:"rule_id"`
	UsageLimit json.Number `json:"usage_limit"`
	PerCust    json.Number `json:"usage_per_customer"`
	TimesUsed  json.Number `json:"times_used"`
	Expiration string      `json:"expiration_date"`
}

// Coupons (shopops.Coupons): the coupons with those codes and their rules'
// names. Codes with a comma or % can't be searched and are left out.
func (c *Client) Coupons(ctx context.Context, codes []string) ([]packet.Coupon, error) {
	var want []string
	for _, s := range codes {
		if s = strings.TrimSpace(s); s != "" && !strings.ContainsAny(s, ",%") {
			want = append(want, s)
		}
	}
	if len(want) == 0 {
		return []packet.Coupon{}, nil
	}
	var list mList[mCoupon]
	q := search{groups: [][]filter{{{"code", strings.Join(want, ","), "in"}}}, pageSize: len(want) * 2}.values()
	if err := c.get(ctx, "/coupons/search", q, &list); err != nil {
		return nil, err
	}
	var rules []string
	for _, m := range list.Items {
		rules = append(rules, m.RuleID.String())
	}
	names := map[string]string{}
	if len(rules) > 0 {
		var rl mList[struct {
			RuleID json.Number `json:"rule_id"`
			Name   string      `json:"name"`
		}]
		q := search{groups: [][]filter{{{"rule_id", strings.Join(dedupe(rules), ","), "in"}}}, pageSize: len(rules)}.values()
		if err := c.get(ctx, "/salesRules/search", q, &rl); err == nil {
			for _, r := range rl.Items {
				names[r.RuleID.String()] = r.Name
			}
		}
	}
	out := make([]packet.Coupon, 0, len(list.Items))
	for _, m := range list.Items {
		out = append(out, packet.Coupon{
			Code: m.Code, Rule: names[m.RuleID.String()], UsageLimit: int(num(m.UsageLimit)), PerCustomer: int(num(m.PerCust)),
			TimesUsed: int(num(m.TimesUsed)), Expires: parseTime(m.Expiration),
		})
	}
	return out, nil
}

// AccountsCreated (shopops.AccountAges): when those customers' accounts
// were made. Without access to customers, none are known.
func (c *Client) AccountsCreated(ctx context.Context, ids []string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	var want []string
	for _, id := range dedupe(ids) {
		if _, err := strconv.ParseUint(id, 10, 63); err == nil {
			want = append(want, id)
		}
	}
	for len(want) > 0 {
		n := min(len(want), 100)
		var list mList[struct {
			ID        json.Number `json:"id"`
			CreatedAt string      `json:"created_at"`
		}]
		q := search{groups: [][]filter{{{"entity_id", strings.Join(want[:n], ","), "in"}}}, pageSize: n}.values()
		q.Set("fields", "items[id,created_at],total_count")
		err := c.get(ctx, "/customers/search", q, &list)
		if errors.Is(err, ErrNotAllowed) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		for _, cu := range list.Items {
			if t := parseTime(cu.CreatedAt); t != nil {
				out[cu.ID.String()] = *t
			}
		}
		want = want[n:]
	}
	return out, nil
}

type mCart struct {
	ID              json.Number     `json:"id"`
	CreatedAt       string          `json:"created_at"`
	UpdatedAt       string          `json:"updated_at"`
	IsActive        json.RawMessage `json:"is_active"`
	ItemsQty        json.Number     `json:"items_qty"`
	CustomerIsGuest json.RawMessage `json:"customer_is_guest"`
	Customer        *struct {
		ID json.Number `json:"id"`
	} `json:"customer"`
	Currency *struct {
		QuoteCurrencyCode string `json:"quote_currency_code"`
	} `json:"currency"`
	Items []struct {
		SKU   string      `json:"sku"`
		Name  string      `json:"name"`
		Qty   json.Number `json:"qty"`
		Price json.Number `json:"price"`
	} `json:"items"`
}

// CartsLeft (shopops.Carts): active carts with items, last changed in
// [since, until). Neither the shopper's email nor name is read.
func (c *Client) CartsLeft(ctx context.Context, since, until time.Time, limit int) ([]packet.LeftCart, bool, error) {
	var list mList[mCart]
	q := search{groups: [][]filter{
		{{"is_active", "1", "eq"}},
		{{"items_count", "0", "gt"}},
		{{"updated_at", magentoTime(since), "gteq"}},
		{{"updated_at", magentoTime(until), "lt"}},
	}, sort: "updated_at", desc: true, pageSize: pageSize(limit)}.values()
	q.Set("fields", "items[id,created_at,updated_at,is_active,items_qty,customer_is_guest,customer[id],currency[quote_currency_code],items[sku,name,qty,price]],total_count")
	if err := c.get(ctx, "/carts/search", q, &list); err != nil {
		return nil, false, err
	}
	out := make([]packet.LeftCart, 0, len(list.Items))
	for _, m := range list.Items {
		if !truthy(m.IsActive) || len(m.Items) == 0 {
			continue
		}
		lc := packet.LeftCart{ID: m.ID.String(), CreatedAt: parseTime(m.CreatedAt), UpdatedAt: parseTime(m.UpdatedAt), Lines: []packet.SalesLine{}}
		lc.Registered = !truthy(m.CustomerIsGuest) && m.Customer != nil && zeroless(m.Customer.ID.String()) != ""
		units := 0
		total := new(big.Rat)
		for _, it := range m.Items {
			q := int(num(it.Qty))
			units += q
			if p, ok := new(big.Rat).SetString(it.Price.String()); ok {
				total.Add(total, p.Mul(p, big.NewRat(int64(q), 1)))
			}
			lc.Lines = append(lc.Lines, packet.SalesLine{SKU: it.SKU, Name: it.Name, Quantity: q})
		}
		lc.Items = units
		if n := int(num(m.ItemsQty)); n > units {
			lc.Items = n
		}
		cur := ""
		if m.Currency != nil {
			cur = strings.ToUpper(m.Currency.QuoteCurrencyCode)
		}
		lc.Value = &packet.Money{Amount: total.FloatString(2), Currency: cur}
		out = append(out, lc)
	}
	return out, list.TotalCount > len(list.Items), nil
}

func dedupe(ss []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
