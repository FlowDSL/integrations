package prestashop

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// psOrder is an order as the Webservice sends it (display=full or a list of
// fields). Values are text: PrestaShop sends numbers as strings.
type psOrder struct {
	ID               text `json:"id"`
	Reference        text `json:"reference"`
	IDCustomer       text `json:"id_customer"`
	IDCarrier        text `json:"id_carrier"`
	IDCurrency       text `json:"id_currency"`
	CurrentState     text `json:"current_state"`
	DateAdd          text `json:"date_add"`
	DateUpd          text `json:"date_upd"`
	TotalPaidTaxIncl text `json:"total_paid_tax_incl"`
	TotalPaid        text `json:"total_paid"`
	TotalPaidReal    text `json:"total_paid_real"`
	Valid            text `json:"valid"`
	Associations     struct {
		OrderRows []struct {
			ProductName      text `json:"product_name"`
			ProductReference text `json:"product_reference"`
			ProductQuantity  text `json:"product_quantity"`
		} `json:"order_rows"`
	} `json:"associations"`
}

// total is what the order costs the customer, tax included.
func (o psOrder) total() string {
	if s := o.TotalPaidTaxIncl.String(); s != "" {
		return s
	}
	return o.TotalPaid.String()
}

// orderState is one of the shop's order states.
type orderState struct {
	Name      string
	Status    string // shared word
	Paid      bool
	Backorder bool
	OnHold    bool
	Failed    bool
}

// defaultStates are PrestaShop's own states as a fresh install numbers them
// (the PS_OS_* configuration values). Shops rarely renumber them; a state a
// module or the owner added is read from its flags instead (stateFromFlags).
var defaultStates = map[string]orderState{
	"1":  {Status: packet.OrderPendingPayment},                          // Awaiting check payment
	"2":  {Status: packet.OrderProcessing, Paid: true},                  // Payment accepted
	"3":  {Status: packet.OrderProcessing, Paid: true},                  // Processing in progress
	"4":  {Status: packet.OrderShipped, Paid: true},                     // Shipped
	"5":  {Status: packet.OrderDelivered, Paid: true},                   // Delivered
	"6":  {Status: packet.OrderCancelled},                               // Canceled
	"7":  {Status: packet.OrderRefunded},                                // Refunded
	"8":  {Status: packet.OrderFailed, Failed: true},                    // Payment error
	"9":  {Status: packet.OrderProcessing, Paid: true, Backorder: true}, // On backorder (paid)
	"10": {Status: packet.OrderPendingPayment},                          // Awaiting bank wire payment
	"11": {Status: packet.OrderProcessing, Paid: true},                  // Remote payment accepted
	"12": {Status: packet.OrderPendingPayment, Backorder: true},         // On backorder (not paid)
	"13": {Status: packet.OrderProcessing},                              // Awaiting Cash On Delivery validation
}

type psState struct {
	ID       text `json:"id"`
	Name     ml   `json:"name"`
	Paid     text `json:"paid"`
	Shipped  text `json:"shipped"`
	Delivery text `json:"delivery"`
	Logable  text `json:"logable"`
	Deleted  text `json:"deleted"`
	Template ml   `json:"template"`
}

func stateFromFlags(s psState) orderState {
	switch {
	case s.Shipped.Bool():
		return orderState{Status: packet.OrderShipped, Paid: s.Paid.Bool()}
	case s.Paid.Bool(), s.Logable.Bool():
		return orderState{Status: packet.OrderProcessing, Paid: s.Paid.Bool()}
	}
	return orderState{Status: packet.OrderUnknown}
}

// orderStates reads the shop's states once per client.
func (c *Client) orderStates(ctx context.Context) (map[string]orderState, error) {
	c.mu.Lock()
	if c.states != nil {
		defer c.mu.Unlock()
		return c.states, nil
	}
	c.mu.Unlock()
	var got struct {
		OrderStates []psState `json:"order_states"`
	}
	if err := c.list(ctx, "order_states", url.Values{"display": {"full"}}, &got); err != nil {
		return nil, err
	}
	m := map[string]orderState{}
	var cancel []string
	for _, s := range got.OrderStates {
		id := s.ID.String()
		st, ok := defaultStates[id]
		if !ok {
			st = stateFromFlags(s)
		}
		// The cancelled state is the one whose customer e-mail is
		// order_canceled (PrestaShop's install data), whatever its id.
		if s.Template.has("order_canceled") && !s.Deleted.Bool() {
			st = orderState{Status: packet.OrderCancelled}
			cancel = append(cancel, id)
		}
		st.Name = s.Name.in(c.lang)
		m[id] = st
	}
	c.mu.Lock()
	c.states, c.cancelIDs = m, cancel
	c.mu.Unlock()
	return m, nil
}

// state returns the order's state; an id the list lacks is unknown.
func (c *Client) state(ctx context.Context, id string) (orderState, error) {
	m, err := c.orderStates(ctx)
	if err != nil {
		return orderState{}, err
	}
	if st, ok := m[id]; ok {
		return st, nil
	}
	if st, ok := defaultStates[id]; ok {
		return st, nil
	}
	return orderState{Status: packet.OrderUnknown}, nil
}

// OrdersByNumber: PrestaShop shows customers a reference (9 letters, e.g.
// XKBKNABJK) and an order id; a number that is all digits is read as an id,
// anything else as a reference. One reference can cover several orders of
// one cart (split shipments).
func (c *Client) OrdersByNumber(ctx context.Context, number string) ([]shop.Order, error) {
	v, ok := filterValue(number)
	if !ok {
		return nil, nil
	}
	q := url.Values{"display": {"full"}, "limit": {"10"}}
	if digitsRE.MatchString(v) {
		q.Set("filter[id]", "["+v+"]")
	} else {
		q.Set("filter[reference]", "["+v+"]")
	}
	var got struct {
		Orders []psOrder `json:"orders"`
	}
	if err := c.list(ctx, "orders", q, &got); err != nil {
		return nil, err
	}
	return c.shopOrders(ctx, got.Orders, func(o psOrder) string {
		if digitsRE.MatchString(v) {
			return o.ID.String()
		}
		return o.Reference.String()
	})
}

// OrdersByEmail finds the customer accounts with exactly this email (guest
// checkouts make one too), then their latest orders.
func (c *Client) OrdersByEmail(ctx context.Context, email string, limit int) ([]shop.Order, error) {
	v, ok := filterValue(email)
	if !ok {
		return nil, nil
	}
	var cs struct {
		Customers []struct {
			ID    text `json:"id"`
			Email text `json:"email"`
		} `json:"customers"`
	}
	if err := c.list(ctx, "customers", url.Values{"filter[email]": {"[" + v + "]"}, "display": {"[id,email]"}, "limit": {"20"}}, &cs); err != nil {
		return nil, err
	}
	var ids []string
	for _, cu := range cs.Customers {
		if shop.NormalizeEmail(cu.Email.String()) == shop.NormalizeEmail(email) {
			ids = append(ids, cu.ID.String())
		}
	}
	ids = uniq(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	q := url.Values{"display": {"full"}, "filter[id_customer]": {anyOf(ids)}, "sort": {"[date_add_DESC]"}, "date": {"1"}, "limit": {strconv.Itoa(min(4*limit, 20))}}
	var got struct {
		Orders []psOrder `json:"orders"`
	}
	if err := c.list(ctx, "orders", q, &got); err != nil {
		return nil, err
	}
	return c.shopOrders(ctx, got.Orders, func(o psOrder) string { return o.Reference.String() })
}

// shopOrders maps orders for shop.Lookup, with each order's customer email
// read for the buyer check. number picks what the customer is shown.
func (c *Client) shopOrders(ctx context.Context, list []psOrder, number func(psOrder) string) ([]shop.Order, error) {
	if len(list) == 0 {
		return nil, nil
	}
	var cids []string
	for _, o := range list {
		cids = append(cids, o.IDCustomer.String())
	}
	emails, err := c.customerEmails(ctx, uniq(cids))
	if err != nil {
		return nil, err
	}
	out := make([]shop.Order, 0, len(list))
	for _, o := range list {
		st, err := c.state(ctx, o.CurrentState.String())
		if err != nil {
			return nil, err
		}
		so := shop.Order{ID: o.ID.String(), Email: emails[o.IDCustomer.String()]}
		so.Number = number(o)
		if so.Number == "" {
			so.Number = o.ID.String()
		}
		so.Status, so.ShopStatus = st.Status, st.Name
		so.PlacedAt = c.at(o.DateAdd.String())
		for _, r := range o.Associations.OrderRows {
			so.Items = append(so.Items, packet.OrderItem{Name: r.ProductName.String(), Quantity: r.ProductQuantity.Int()})
		}
		out = append(out, so)
	}
	return out, nil
}

func (c *Client) customerEmails(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range chunks(ids, 50) {
		var cs struct {
			Customers []struct {
				ID    text `json:"id"`
				Email text `json:"email"`
			} `json:"customers"`
		}
		if err := c.list(ctx, "customers", url.Values{"filter[id]": {anyOf(part)}, "display": {"[id,email]"}}, &cs); err != nil {
			return nil, err
		}
		for _, cu := range cs.Customers {
			out[cu.ID.String()] = cu.Email.String()
		}
	}
	return out, nil
}

// Track reads the order's carrier records: the tracking number, and the
// carrier's name and tracking link (PrestaShop's carrier URL with @ where
// the number goes).
func (c *Client) Track(ctx context.Context, o *shop.Order) error {
	if !digitsRE.MatchString(o.ID) {
		return nil
	}
	var oc struct {
		OrderCarriers []struct {
			IDCarrier      text `json:"id_carrier"`
			TrackingNumber text `json:"tracking_number"`
			DateAdd        text `json:"date_add"`
		} `json:"order_carriers"`
	}
	err := c.list(ctx, "order_carriers", url.Values{"filter[id_order]": {"[" + o.ID + "]"}, "display": {"[id_carrier,tracking_number,date_add]"}}, &oc)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var ids []string
	for _, r := range oc.OrderCarriers {
		ids = append(ids, r.IDCarrier.String())
	}
	carriers := map[string]struct{ name, url string }{}
	if ids = uniq(ids); len(ids) > 0 {
		var cs struct {
			Carriers []struct {
				ID   text `json:"id"`
				Name text `json:"name"`
				URL  text `json:"url"`
			} `json:"carriers"`
		}
		if err := c.list(ctx, "carriers", url.Values{"filter[id]": {anyOf(ids)}, "display": {"[id,name,url]"}}, &cs); err != nil {
			return err
		}
		for _, cr := range cs.Carriers {
			carriers[cr.ID.String()] = struct{ name, url string }{cr.Name.String(), cr.URL.String()}
		}
	}
	var methods []string
	for _, r := range oc.OrderCarriers {
		cr := carriers[r.IDCarrier.String()]
		if cr.name != "" {
			methods = append(methods, cr.name)
		}
		num := r.TrackingNumber.String()
		if num == "" {
			continue
		}
		s := packet.Shipment{Carrier: cr.name, TrackingNumber: num, ShippedAt: c.at(r.DateAdd.String())}
		if cr.url != "" && strings.Contains(cr.url, "@") {
			s.TrackingURL = strings.ReplaceAll(cr.url, "@", url.QueryEscape(num))
		}
		o.Shipments = append(o.Shipments, s)
	}
	if o.ShippingMethod == "" {
		o.ShippingMethod = strings.Join(dedupe(methods), ", ")
	}
	return nil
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
