// Package woocommerce reads orders from a WooCommerce shop over its REST API
// (wc/v3) and registers as the "woocommerce" shop provider. Orders only:
// LowStock and Customer return shop.ErrNotSupported, and connect.Providers
// offers only the orders capability.
//
// Access is a REST API key the shop owner makes with Read permission
// (WooCommerce > Settings > Advanced > REST API). The client sends only GET
// requests, over HTTPS, with the key in HTTP Basic auth as WooCommerce
// documents for HTTPS; never in the query string, where it would reach
// server logs. WooCommerce has no way to tell a client a key's permission,
// so a Read/Write key is not refused; it is never used to change anything.
//
// The shop's address is one the owner typed: requests go through
// egress.HTTPClient (public addresses only, checked after DNS, no redirects).
//
// Tracking: core WooCommerce keeps no tracking numbers. When the WooCommerce
// Shipment Tracking extension is installed, its REST route
// (wc-shipment-tracking/v3) gives the carrier, number and link.
package woocommerce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

func init() {
	shop.Register(connect.WooCommerce, func(_ context.Context, a connect.Account) (shop.Shop, error) {
		return New(a)
	})
}

// maxBody caps one answer. A page of 20 orders is far smaller.
const maxBody = 4 << 20

// Client is one WooCommerce shop.
type Client struct {
	base        string // https://example.com[/path]
	key, secret string
	http        *http.Client
}

// Option changes a Client.
type Option func(*Client)

// WithHTTPClient replaces the egress client (tests, self-hosted setups).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a client for a resolved woocommerce account: BaseURL, and the
// key's consumer key and secret.
func New(a connect.Account, opts ...Option) (*Client, error) {
	if a.Provider != connect.WooCommerce {
		return nil, fmt.Errorf("woocommerce: account provider is %q", a.Provider)
	}
	base, err := egress.StoreURL(a.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("woocommerce: shop address: %w", err)
	}
	if a.ConsumerKey == "" || a.ConsumerSecret == "" {
		return nil, fmt.Errorf("woocommerce: %w: the REST API key is missing", connect.ErrNeedsReconnect)
	}
	c := &Client{base: base, key: a.ConsumerKey, secret: a.ConsumerSecret, http: egress.HTTPClient(false, 20*time.Second)}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Check makes one small read with the key, for a host to call before it
// saves the account: the address answers as a WooCommerce shop and the key
// may read orders.
func (c *Client) Check(ctx context.Context) error {
	var orders []wooOrder
	return c.get(ctx, "/wp-json/wc/v3/orders", url.Values{"per_page": {"1"}, "_fields": {"id"}}, &orders)
}

// LookupOrder is shop.FindOrder over this shop: the buyer check is shared.
func (c *Client) LookupOrder(ctx context.Context, req packet.OrderLookupRequested, opt shop.LookupOptions) (packet.OrderLookup, error) {
	return shop.FindOrder(ctx, c, req, opt)
}

// LowStock is not built for WooCommerce.
func (c *Client) LowStock(context.Context, packet.StockRequested, shop.StockOptions) (packet.StockLevels, error) {
	return packet.StockLevels{}, shop.ErrNotSupported
}

// Customer is not built for WooCommerce.
func (c *Client) Customer(context.Context, packet.CustomerLookupRequested) (packet.CustomerLookup, error) {
	return packet.CustomerLookup{}, shop.ErrNotSupported
}

// OrdersByNumber: WooCommerce's order number is its id unless a plugin
// numbers orders itself. A number that is all digits is read by id first;
// the shop's search covers plugin numbers.
func (c *Client) OrdersByNumber(ctx context.Context, number string) ([]shop.Candidate, error) {
	if _, err := strconv.ParseUint(number, 10, 63); err == nil {
		var o wooOrder
		err := c.get(ctx, "/wp-json/wc/v3/orders/"+number, url.Values{"_fields": {orderFields}}, &o)
		switch {
		case err == nil && strings.EqualFold(shop.NormalizeNumber(o.number()), number):
			return []shop.Candidate{o.candidate()}, nil
		case err != nil && !errors.Is(err, errNotFound):
			return nil, err
		}
	}
	var list []wooOrder
	q := url.Values{"search": {number}, "per_page": {"10"}, "_fields": {orderFields}}
	if err := c.get(ctx, "/wp-json/wc/v3/orders", q, &list); err != nil {
		return nil, err
	}
	return candidates(list), nil
}

// OrdersByEmail searches the shop for the address (WooCommerce's order search
// covers billing fields), newest first; shop.FindOrder keeps only orders
// whose billing email is exactly the address.
func (c *Client) OrdersByEmail(ctx context.Context, email string) ([]shop.Candidate, error) {
	var list []wooOrder
	q := url.Values{"search": {email}, "per_page": {"20"}, "orderby": {"date"}, "order": {"desc"}, "_fields": {orderFields}}
	if err := c.get(ctx, "/wp-json/wc/v3/orders", q, &list); err != nil {
		return nil, err
	}
	return candidates(list), nil
}

// Complete reads the Shipment Tracking extension's trackings for an order
// that passed the buyer check. A shop without the extension answers 404 (no
// such route): no tracking.
func (c *Client) Complete(ctx context.Context, cand *shop.Candidate, opt shop.LookupOptions) error {
	var ts []wooTracking
	err := c.get(ctx, "/wp-json/wc-shipment-tracking/v3/orders/"+url.PathEscape(cand.ID)+"/shipment-trackings", nil, &ts)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	o := &cand.Order
	o.Tracking = "included"
	for _, t := range ts {
		carrier := first(t.CustomTrackingProvider, t.TrackingProvider)
		code := carrierCode(carrier)
		link := first(t.CustomTrackingLink, t.TrackingLink)
		if link == "" {
			link = shop.TrackingURL(opt.TrackingLinks[code], t.TrackingNumber)
		}
		if t.TrackingNumber == "" && link == "" {
			continue
		}
		shipped := parseTime(string(t.DateShipped))
		if shipped == nil {
			shipped = o.UpdatedAt
		}
		s := packet.ShopShipment{Tracks: []packet.ShopTrack{{Carrier: carrier, CarrierCode: code, Number: t.TrackingNumber, URL: link}}}
		if shipped != nil {
			s.ShippedAt = *shipped
		}
		o.Shipments = append(o.Shipments, s)
	}
	if len(o.Shipments) > 0 && o.Status == packet.StatusProcessing {
		o.Status = packet.StatusShipped
	}
	return nil
}

// orderFields is all the client reads of an order (_fields, WordPress REST):
// the billing email only for the buyer check, never the address or phone.
const orderFields = "id,number,status,currency,total,date_created_gmt,date_modified_gmt,billing.email,billing.first_name,line_items.name,line_items.sku,line_items.quantity,line_items.price"

type wooOrder struct {
	ID              json.Number `json:"id"`
	Number          string      `json:"number"`
	Status          string      `json:"status"`
	Currency        string      `json:"currency"`
	Total           string      `json:"total"`
	DateCreatedGMT  string      `json:"date_created_gmt"`
	DateModifiedGMT string      `json:"date_modified_gmt"`
	Billing         struct {
		Email     string `json:"email"`
		FirstName string `json:"first_name"`
	} `json:"billing"`
	LineItems []struct {
		Name     string      `json:"name"`
		SKU      string      `json:"sku"`
		Quantity json.Number `json:"quantity"`
		Price    json.Number `json:"price"`
	} `json:"line_items"`
}

func (w wooOrder) number() string { return first(w.Number, w.ID.String()) }

func (w wooOrder) candidate() shop.Candidate {
	o := packet.ShopOrder{
		Number: w.number(), Status: status(w.Status), StatusCode: w.Status,
		Currency: w.Currency, GrandTotal: w.Total, CustomerFirstName: w.Billing.FirstName,
		Items: []packet.OrderItem{}, Shipments: []packet.ShopShipment{},
	}
	if t := parseTime(w.DateCreatedGMT + "Z"); t != nil {
		o.PlacedAt = *t
	}
	o.UpdatedAt = parseTime(w.DateModifiedGMT + "Z")
	for _, li := range w.LineItems {
		q, _ := li.Quantity.Float64()
		item := packet.OrderItem{SKU: li.SKU, Name: li.Name, QtyOrdered: q}
		if li.Price != "" {
			item.Price = li.Price.String()
		}
		o.Items = append(o.Items, item)
	}
	return shop.Candidate{Order: o, Email: w.Billing.Email, ID: w.ID.String()}
}

func candidates(list []wooOrder) []shop.Candidate {
	out := make([]shop.Candidate, 0, len(list))
	for _, w := range list {
		out = append(out, w.candidate())
	}
	return out
}

// status maps WooCommerce's order statuses to the shared ones. "completed"
// means fulfilled in WooCommerce: shipped, not known to be delivered.
// Statuses added by plugins keep their word in StatusCode; the common
// "shipped" and "delivered" ones are recognised.
func status(s string) string {
	switch strings.TrimPrefix(s, "wc-") {
	case "pending", "checkout-draft":
		return packet.StatusPending
	case "processing":
		return packet.StatusProcessing
	case "on-hold":
		return packet.StatusOnHold
	case "completed", "shipped":
		return packet.StatusShipped
	case "partial-shipped", "partially-shipped":
		return packet.StatusPartlyShipped
	case "delivered":
		return packet.StatusDelivered
	case "cancelled":
		return packet.StatusCancelled
	case "refunded":
		return packet.StatusRefunded
	}
	return packet.StatusUnknown
}

type wooTracking struct {
	TrackingProvider       string `json:"tracking_provider"`
	CustomTrackingProvider string `json:"custom_tracking_provider"`
	TrackingNumber         string `json:"tracking_number"`
	TrackingLink           string `json:"tracking_link"`
	CustomTrackingLink     string `json:"custom_tracking_link"`
	DateShipped            flex   `json:"date_shipped"`
}

// flex is a JSON string or number, as text: the extension has sent dates
// both as "2026-12-04" and as Unix seconds.
type flex string

func (f *flex) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*f = flex(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err == nil {
		*f = flex(n.String())
	}
	return nil
}

func carrierCode(carrier string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(carrier)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	if b.Len() > 64 {
		return b.String()[:64]
	}
	return b.String()
}

// parseTime reads RFC 3339, a plain date, or Unix seconds.
func parseTime(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" || s == "Z" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			t = t.UTC()
			return &t
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		t := time.Unix(n, 0).UTC()
		return &t
	}
	return nil
}

func first(ss ...string) string {
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

var errNotFound = errors.New("woocommerce: not found")

// Error is a failed request. It never holds the key or the query string.
type Error struct {
	Status int
	Code   string // WooCommerce's error code, e.g. woocommerce_rest_cannot_view
	After  time.Duration
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("woocommerce: HTTP %d (%s)", e.Status, e.Code)
	}
	return fmt.Sprintf("woocommerce: HTTP %d", e.Status)
}

// Temporary: the shop or its host failed; try later.
func (e *Error) Temporary() bool { return e.Status >= 500 || e.Status == http.StatusRequestTimeout }

// RateLimited: the shop or its host is throttling.
func (e *Error) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

// ErrNotAShop means the address answered, but not as WooCommerce does.
var ErrNotAShop = errors.New("woocommerce: the address did not answer as a WooCommerce shop")

func (c *Client) get(ctx context.Context, path string, q url.Values, into any) error {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("woocommerce: %w", err)
	}
	req.SetBasicAuth(c.key, c.secret)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "flowdsl-integrations (+https://flowdsl.com)")
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL: it carries the search
		}
		return fmt.Errorf("woocommerce: %w", err)
	}
	if err := egress.CheckRedirect(resp); err != nil {
		resp.Body.Close()
		return err
	}
	body, err := egress.ReadBody(resp, maxBody)
	if err != nil {
		return fmt.Errorf("woocommerce: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		var we struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(body, &we)
		e := &Error{Status: resp.StatusCode, Code: we.Code}
		switch resp.StatusCode {
		case http.StatusNotFound:
			return fmt.Errorf("%w: %v", errNotFound, e)
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("%w: %v", connect.ErrNeedsReconnect, e)
		case http.StatusTooManyRequests:
			if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
				e.After = time.Duration(s) * time.Second
			}
		}
		return e
	}
	if err := json.Unmarshal(body, into); err != nil {
		return ErrNotAShop
	}
	return nil
}
