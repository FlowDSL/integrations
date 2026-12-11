package prestashop

import (
	"context"
	"errors"
	"math/big"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shopops"
)

var _ shopops.Reports = (*Client)(nil)

// far is the open end of a date filter.
var far = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

// orderFields is what the owner's order reads ask for (no address, phone or
// payment details).
const orderFields = "[id,reference,id_customer,id_currency,current_state,date_add,date_upd,total_paid_tax_incl,total_paid,total_paid_real,valid]"

func (c *Client) currencyCodes(ctx context.Context) (map[string]string, error) {
	c.mu.Lock()
	if c.currencies != nil {
		defer c.mu.Unlock()
		return c.currencies, nil
	}
	c.mu.Unlock()
	var got struct {
		Currencies []struct {
			ID      text `json:"id"`
			ISOCode text `json:"iso_code"`
		} `json:"currencies"`
	}
	if err := c.list(ctx, "currencies", url.Values{"display": {"[id,iso_code]"}}, &got); err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, cu := range got.Currencies {
		m[cu.ID.String()] = strings.ToUpper(cu.ISOCode.String())
	}
	c.mu.Lock()
	c.currencies = m
	c.mu.Unlock()
	return m, nil
}

// ownerOrder maps an order for the owner's reads.
func (c *Client) ownerOrder(ctx context.Context, o psOrder, cur map[string]string) (shopops.Order, error) {
	st, err := c.state(ctx, o.CurrentState.String())
	if err != nil {
		return shopops.Order{}, err
	}
	out := shopops.Order{CustomerID: o.IDCustomer.String(), Backorder: st.Backorder, OnHold: st.OnHold, Failed: st.Failed}
	out.Number = o.Reference.String()
	if out.Number == "" {
		out.Number = o.ID.String()
	}
	out.Status, out.ShopStatus, out.Paid = st.Status, st.Name, st.Paid
	out.PlacedAt, out.UpdatedAt = c.at(o.DateAdd.String()), c.at(o.DateUpd.String())
	if t := o.total(); t != "" {
		out.Total = &packet.Money{Amount: t, Currency: cur[o.IDCurrency.String()]}
	}
	units := 0
	for _, r := range o.Associations.OrderRows {
		q := r.ProductQuantity.Int()
		units += q
		out.Lines = append(out.Lines, packet.SalesLine{SKU: r.ProductReference.String(), Name: r.ProductName.String(), Quantity: q})
	}
	out.Items = units
	return out, nil
}

// openStates are the state ids whose orders are not finished.
func (c *Client) openStates(ctx context.Context) ([]string, error) {
	m, err := c.orderStates(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for id, st := range m {
		switch st.Status {
		case packet.OrderShipped, packet.OrderDelivered, packet.OrderCancelled, packet.OrderRefunded:
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { a, _ := strconv.Atoi(ids[i]); b, _ := strconv.Atoi(ids[j]); return a < b })
	return uniq(ids), nil
}

// OpenOrders reads the unfinished orders placed since, oldest first, with
// the customer's company when the key may read customers.
func (c *Client) OpenOrders(ctx context.Context, since time.Time, limit int) ([]shopops.Order, bool, error) {
	states, err := c.openStates(ctx)
	if err != nil || len(states) == 0 {
		return nil, false, err
	}
	cur, err := c.currencyCodes(ctx)
	if err != nil {
		return nil, false, err
	}
	q := url.Values{"display": {orderFields}, "filter[current_state]": {anyOf(states)}, "filter[date_add]": {c.dateRange(since, far)},
		"date": {"1"}, "sort": {"[date_add_ASC]"}, "limit": {"0," + strconv.Itoa(limit+1)}}
	var got struct {
		Orders []psOrder `json:"orders"`
	}
	if err := c.list(ctx, "orders", q, &got); err != nil {
		return nil, false, err
	}
	more := len(got.Orders) > limit
	if more {
		got.Orders = got.Orders[:limit]
	}
	out := make([]shopops.Order, 0, len(got.Orders))
	var cids []string
	for _, o := range got.Orders {
		oo, err := c.ownerOrder(ctx, o, cur)
		if err != nil {
			return nil, false, err
		}
		out = append(out, oo)
		cids = append(cids, oo.CustomerID)
	}
	if companies, err := c.companies(ctx, uniq(cids)); err == nil {
		for i := range out {
			out[i].Company = companies[out[i].CustomerID]
		}
	} else if !optional(err) {
		return nil, false, err
	}
	return out, more, nil
}

// optional: the key may not read an optional resource; go on without it.
func optional(err error) bool {
	var ae *AccessError
	return errors.As(err, &ae) || errors.Is(err, errUnknownResource)
}

func (c *Client) companies(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range chunks(ids, 50) {
		var cs struct {
			Customers []struct {
				ID      text `json:"id"`
				Company text `json:"company"`
			} `json:"customers"`
		}
		if err := c.list(ctx, "customers", url.Values{"filter[id]": {anyOf(part)}, "display": {"[id,company]"}}, &cs); err != nil {
			return nil, err
		}
		for _, cu := range cs.Customers {
			out[cu.ID.String()] = cu.Company.String()
		}
	}
	return out, nil
}

// OrdersPlaced reads the orders placed in [since, until), with their lines.
func (c *Client) OrdersPlaced(ctx context.Context, since, until time.Time, limit int) ([]shopops.Order, bool, error) {
	cur, err := c.currencyCodes(ctx)
	if err != nil {
		return nil, false, err
	}
	var out []shopops.Order
	more := false
	for offset := 0; len(out) < limit; offset += pageSize {
		n := min(pageSize, limit-len(out)+1)
		q := url.Values{"display": {"full"}, "filter[date_add]": {c.dateRange(since, until)}, "date": {"1"},
			"sort": {"[date_add_ASC]"}, "limit": {strconv.Itoa(offset) + "," + strconv.Itoa(n)}}
		var got struct {
			Orders []psOrder `json:"orders"`
		}
		if err := c.list(ctx, "orders", q, &got); err != nil {
			return nil, false, err
		}
		for _, o := range got.Orders {
			if len(out) == limit {
				more = true
				break
			}
			oo, err := c.ownerOrder(ctx, o, cur)
			if err != nil {
				return nil, false, err
			}
			out = append(out, oo)
		}
		if more || len(got.Orders) < n {
			break
		}
	}
	return out, more, nil
}

// LowStock reads the stock rows at or below the highest low-stock level in
// play (the owner's atOrBelow, or a product's own higher level), then keeps
// each row at or below its own product's level.
func (c *Client) LowStock(ctx context.Context, atOrBelow, limit int) ([]packet.StockItem, bool, error) {
	// Products whose own level is above the default widen the stock read.
	var hi struct {
		Products []struct {
			ID        text `json:"id"`
			Threshold text `json:"low_stock_threshold"`
		} `json:"products"`
	}
	maxLevel := atOrBelow
	if err := c.list(ctx, "products", url.Values{"display": {"[id,low_stock_threshold]"}, "filter[low_stock_threshold]": {">[" + strconv.Itoa(atOrBelow) + "]"}, "limit": {"500"}}, &hi); err != nil && !optional(err) {
		return nil, false, err
	}
	for _, p := range hi.Products {
		maxLevel = max(maxLevel, p.Threshold.Int())
	}
	var sa struct {
		StockAvailables []struct {
			IDProduct   text `json:"id_product"`
			IDAttribute text `json:"id_product_attribute"`
			Quantity    text `json:"quantity"`
		} `json:"stock_availables"`
	}
	q := url.Values{"display": {"[id,id_product,id_product_attribute,quantity]"}, "filter[quantity]": {"[-1000000," + strconv.Itoa(maxLevel) + "]"},
		"sort": {"[quantity_ASC]"}, "limit": {"0,1000"}}
	if err := c.list(ctx, "stock_availables", q, &sa); err != nil {
		return nil, false, err
	}
	// A product with combinations has a row per combination and a total row
	// (attribute 0); keep the combinations.
	hasCombos := map[string]bool{}
	for _, r := range sa.StockAvailables {
		if r.IDAttribute.String() != "0" && r.IDAttribute.String() != "" {
			hasCombos[r.IDProduct.String()] = true
		}
	}
	var pids, aids []string
	for _, r := range sa.StockAvailables {
		pids = append(pids, r.IDProduct.String())
		aids = append(aids, r.IDAttribute.String())
	}
	products, err := c.products(ctx, uniq(pids))
	if err != nil {
		return nil, false, err
	}
	variants, err := c.variants(ctx, uniq(aids))
	if err != nil && !optional(err) {
		return nil, false, err
	}
	var sids []string
	for _, p := range products {
		sids = append(sids, p.supplier)
	}
	suppliers, err := c.suppliers(ctx, uniq(sids))
	if err != nil && !optional(err) {
		return nil, false, err
	}
	var out []packet.StockItem
	more := false
	for _, r := range sa.StockAvailables {
		pid, aid := r.IDProduct.String(), r.IDAttribute.String()
		p, ok := products[pid]
		if !ok || !p.active || (aid == "0" && hasCombos[pid]) {
			continue
		}
		level := atOrBelow
		if p.threshold > 0 {
			level = p.threshold
		}
		qty := r.Quantity.Int()
		if qty > level {
			continue
		}
		if len(out) == limit {
			more = true
			break
		}
		it := packet.StockItem{SKU: p.sku, Name: p.name, Quantity: qty, Threshold: level, Supplier: suppliers[p.supplier]}
		if aid != "0" && aid != "" {
			it.Variant = variants[aid]
			if it.Variant == "" {
				it.Variant = "#" + aid
			}
		}
		out = append(out, it)
	}
	return out, more, nil
}

type product struct {
	sku, name, supplier string
	threshold           int
	active              bool
}

func (c *Client) products(ctx context.Context, ids []string) (map[string]product, error) {
	out := map[string]product{}
	for _, part := range chunks(ids, 50) {
		var ps struct {
			Products []struct {
				ID         text  `json:"id"`
				Reference  text  `json:"reference"`
				Name       ml    `json:"name"`
				Threshold  text  `json:"low_stock_threshold"`
				IDSupplier text  `json:"id_supplier"`
				Active     *text `json:"active"`
			} `json:"products"`
		}
		if err := c.list(ctx, "products", url.Values{"filter[id]": {anyOf(part)}, "display": {"[id,reference,name,low_stock_threshold,id_supplier,active]"}}, &ps); err != nil {
			return nil, err
		}
		for _, p := range ps.Products {
			out[p.ID.String()] = product{sku: p.Reference.String(), name: p.Name.in(c.lang), supplier: p.IDSupplier.String(),
				threshold: p.Threshold.Int(), active: p.Active == nil || p.Active.Bool()}
		}
	}
	return out, nil
}

func (c *Client) variants(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range chunks(ids, 50) {
		var cs struct {
			Combinations []struct {
				ID        text `json:"id"`
				Reference text `json:"reference"`
			} `json:"combinations"`
		}
		if err := c.list(ctx, "combinations", url.Values{"filter[id]": {anyOf(part)}, "display": {"[id,reference]"}}, &cs); err != nil {
			return out, err
		}
		for _, cb := range cs.Combinations {
			out[cb.ID.String()] = cb.Reference.String()
		}
	}
	return out, nil
}

func (c *Client) suppliers(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	var ss struct {
		Suppliers []struct {
			ID   text `json:"id"`
			Name text `json:"name"`
		} `json:"suppliers"`
	}
	if err := c.list(ctx, "suppliers", url.Values{"filter[id]": {anyOf(ids)}, "display": {"[id,name]"}}, &ss); err != nil {
		return out, err
	}
	for _, s := range ss.Suppliers {
		out[s.ID.String()] = s.Name.String()
	}
	return out, nil
}

// returnStates are PrestaShop's merchandise return states as a fresh
// install numbers them. The Webservice has no resource for their names.
var returnStates = map[string]string{
	"1": packet.ReturnRequested, // Waiting for confirmation
	"2": packet.ReturnApproved,  // Waiting for package
	"3": packet.ReturnReceived,  // Package received
	"4": packet.ReturnDenied,    // Return denied
	"5": packet.ReturnCompleted, // Return completed
}

// Returns reads merchandise returns opened or changed since. The
// order_returns resource is in PrestaShop's source but not in every version's
// docs; a shop without it gives shopops.ErrNotSupported.
func (c *Client) Returns(ctx context.Context, since time.Time, limit int) ([]packet.ShopReturn, bool, error) {
	var got struct {
		OrderReturns []struct {
			ID         text `json:"id"`
			IDOrder    text `json:"id_order"`
			IDCustomer text `json:"id_customer"`
			State      text `json:"state"`
			Question   text `json:"question"`
			DateAdd    text `json:"date_add"`
			DateUpd    text `json:"date_upd"`
		} `json:"order_returns"`
	}
	q := url.Values{"display": {"full"}, "filter[date_upd]": {c.dateRange(since, far)}, "date": {"1"}, "sort": {"[date_add_ASC]"}, "limit": {"0," + strconv.Itoa(limit+1)}}
	err := c.list(ctx, "order_returns", q, &got)
	if errors.Is(err, errUnknownResource) {
		return nil, false, shopops.ErrNotSupported
	}
	if err != nil {
		return nil, false, err
	}
	more := len(got.OrderReturns) > limit
	if more {
		got.OrderReturns = got.OrderReturns[:limit]
	}
	var oids, cids []string
	for _, r := range got.OrderReturns {
		oids = append(oids, r.IDOrder.String())
		cids = append(cids, r.IDCustomer.String())
	}
	refs := map[string]string{}
	for _, part := range chunks(uniq(oids), 50) {
		var os struct {
			Orders []psOrder `json:"orders"`
		}
		if err := c.list(ctx, "orders", url.Values{"filter[id]": {anyOf(part)}, "display": {"[id,reference]"}}, &os); err != nil {
			return nil, false, err
		}
		for _, o := range os.Orders {
			refs[o.ID.String()] = o.Reference.String()
		}
	}
	companies, err := c.companies(ctx, uniq(cids))
	if err != nil && !optional(err) {
		return nil, false, err
	}
	out := make([]packet.ShopReturn, 0, len(got.OrderReturns))
	for _, r := range got.OrderReturns {
		st, ok := returnStates[r.State.String()]
		if !ok {
			st = packet.ReturnUnknown
		}
		num := refs[r.IDOrder.String()]
		if num == "" {
			num = r.IDOrder.String()
		}
		out = append(out, packet.ShopReturn{
			ID: r.ID.String(), OrderNumber: num, Status: st, ShopStatus: "state " + r.State.String(),
			RequestedAt: c.at(r.DateAdd.String()), UpdatedAt: c.at(r.DateUpd.String()),
			CustomerText: r.Question.String(), Company: companies[r.IDCustomer.String()],
		})
	}
	return out, more, nil
}

// risks are PrestaShop's risk levels as a fresh install numbers them; the
// Webservice has no resource for them.
var risks = map[string]string{"0": packet.RiskNone, "1": packet.RiskNone, "2": packet.RiskLow, "3": packet.RiskMedium, "4": packet.RiskHigh}

// CompanyAccounts reads the customer accounts with a company (B2B mode's
// fields), newest first, and each one's unpaid orders: valid orders in a
// state that is not paid, cancelled, refunded or failed. PrestaShop's own
// Outstanding figure is invoices minus payments; this one is from orders,
// which the Webservice lists.
func (c *Client) CompanyAccounts(ctx context.Context, now time.Time, limit int) ([]packet.CompanyAccount, bool, error) {
	type psCustomer struct {
		ID          text `json:"id"`
		Company     text `json:"company"`
		Siret       text `json:"siret"`
		Ape         text `json:"ape"`
		Website     text `json:"website"`
		Group       text `json:"id_default_group"`
		DateAdd     text `json:"date_add"`
		Active      text `json:"active"`
		Outstanding text `json:"outstanding_allow_amount"`
		PayDays     text `json:"max_payment_days"`
		Risk        text `json:"id_risk"`
	}
	var accounts []psCustomer
	more := false
	for offset := 0; offset < 2000; offset += pageSize {
		var cs struct {
			Customers []psCustomer `json:"customers"`
		}
		q := url.Values{"display": {"[id,company,siret,ape,website,id_default_group,date_add,active,outstanding_allow_amount,max_payment_days,id_risk]"},
			"filter[deleted]": {"[0]"}, "filter[is_guest]": {"[0]"}, "sort": {"[id_DESC]"}, "limit": {strconv.Itoa(offset) + "," + strconv.Itoa(pageSize)}}
		if err := c.list(ctx, "customers", q, &cs); err != nil {
			return nil, false, err
		}
		for _, cu := range cs.Customers {
			if cu.Company.String() == "" {
				continue
			}
			if len(accounts) == limit {
				more = true
				break
			}
			accounts = append(accounts, cu)
		}
		if more || len(cs.Customers) < pageSize {
			break
		}
		if offset+pageSize >= 2000 {
			more = true
		}
	}
	groups, err := c.groupNames(ctx)
	if err != nil && !optional(err) {
		return nil, false, err
	}
	var ids []string
	for _, a := range accounts {
		ids = append(ids, a.ID.String())
	}
	unpaid, err := c.unpaidOrders(ctx, uniq(ids))
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.CompanyAccount, 0, len(accounts))
	for _, a := range accounts {
		risk, ok := risks[a.Risk.String()]
		if !ok {
			risk = packet.RiskUnknown
		}
		if a.Risk.String() == "" {
			risk = packet.RiskNone
		}
		ca := packet.CompanyAccount{
			ID: a.ID.String(), Company: a.Company.String(), RegistrationNumber: a.Siret.String(), ActivityCode: a.Ape.String(),
			Website: a.Website.String(), Group: groups[a.Group.String()], CreatedAt: c.at(a.DateAdd.String()),
			Active: a.Active.Bool(), PaymentDays: a.PayDays.Int(), Risk: risk,
		}
		if lim := a.Outstanding.String(); lim != "" && lim != "0" && !strings.HasPrefix(lim, "0.000") {
			ca.CreditLimit = &packet.Money{Amount: lim}
		}
		shopops.Credit(&ca, unpaid[ca.ID], now)
		out = append(out, ca)
	}
	return out, more, nil
}

func (c *Client) groupNames(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	var gs struct {
		Groups []struct {
			ID   text `json:"id"`
			Name ml   `json:"name"`
		} `json:"groups"`
	}
	if err := c.list(ctx, "groups", url.Values{"display": {"[id,name]"}}, &gs); err != nil {
		return out, err
	}
	for _, g := range gs.Groups {
		out[g.ID.String()] = g.Name.in(c.lang)
	}
	return out, nil
}

// unpaidOrders reads each customer's orders that are not paid and still
// stand, with the amount left to pay as Total.
func (c *Client) unpaidOrders(ctx context.Context, customers []string) (map[string][]shopops.Order, error) {
	out := map[string][]shopops.Order{}
	if len(customers) == 0 {
		return out, nil
	}
	m, err := c.orderStates(ctx)
	if err != nil {
		return nil, err
	}
	var states []string
	for id, st := range m {
		if st.Paid || st.Failed || st.Status == packet.OrderCancelled || st.Status == packet.OrderRefunded {
			continue
		}
		states = append(states, id)
	}
	if states = uniq(states); len(states) == 0 {
		return out, nil
	}
	sort.Strings(states)
	cur, err := c.currencyCodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, part := range chunks(customers, 50) {
		var got struct {
			Orders []psOrder `json:"orders"`
		}
		q := url.Values{"display": {orderFields}, "filter[id_customer]": {anyOf(part)}, "filter[current_state]": {anyOf(states)}, "limit": {"0,1000"}}
		if err := c.list(ctx, "orders", q, &got); err != nil {
			return nil, err
		}
		for _, o := range got.Orders {
			oo, err := c.ownerOrder(ctx, o, cur)
			if err != nil {
				return nil, err
			}
			if left := remaining(o.total(), o.TotalPaidReal.String()); left != "" {
				oo.Total = &packet.Money{Amount: left, Currency: cur[o.IDCurrency.String()]}
			} else {
				continue
			}
			out[oo.CustomerID] = append(out[oo.CustomerID], oo)
		}
	}
	return out, nil
}

// remaining is total minus paid, as decimal text, or "" when nothing is left.
func remaining(total, paid string) string {
	t, ok := new(big.Rat).SetString(total)
	if !ok {
		return ""
	}
	if p, ok := new(big.Rat).SetString(paid); ok {
		t.Sub(t, p)
	}
	if t.Cmp(big.NewRat(1, 200)) < 0 { // under half a cent: paid
		return ""
	}
	return t.FloatString(2)
}
