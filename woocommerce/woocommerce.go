// Package woocommerce reads orders from a WooCommerce shop over its REST API
// (wc/v3) and registers as the "woocommerce" shop provider.
//
// Access is a REST API key the shop owner makes with Read permission
// (WooCommerce > Settings > Advanced > REST API). The client sends only GET
// requests, over HTTPS, with the key in HTTP Basic auth as WooCommerce
// documents for HTTPS (never in the query string, where it would reach
// server logs). WooCommerce has no way to tell a client a key's permission,
// so a Read/Write key is not refused; it is never used to change anything.
//
// The shop's address is one the owner typed, so requests go through
// egress.Client: public addresses only, checked after DNS, no redirects.
//
// Tracking: core WooCommerce keeps no tracking numbers. When the WooCommerce
// Shipment Tracking extension is installed, its REST route
// (wc-shipment-tracking/v3) gives the carrier, number and link; without it an
// order has a status and no tracking.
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

// WithHTTPClient replaces the egress client (tests).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a client for a resolved woocommerce account: StoreURL, and the
// key's consumer key and secret as APIKey and APISecret.
func New(a connect.Account, opts ...Option) (*Client, error) {
	if a.Provider != connect.WooCommerce {
		return nil, fmt.Errorf("woocommerce: account provider is %q", a.Provider)
	}
	base, err := egress.StoreURL(a.StoreURL)
	if err != nil {
		return nil, fmt.Errorf("woocommerce: shop address: %w", err)
	}
	if a.APIKey == "" || a.APISecret == "" {
		return nil, fmt.Errorf("woocommerce: %w: the REST API key is missing", connect.ErrNeedsReconnect)
	}
	c := &Client{base: base, key: a.APIKey, secret: a.APISecret, http: egress.Client(egress.Options{})}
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

// OrdersByNumber: WooCommerce's order number is its id unless a plugin
// numbers orders itself. A number that is all digits is read by id first;
// the shop's search covers plugin numbers.
func (c *Client) OrdersByNumber(ctx context.Context, number string) ([]shop.Order, error) {
	if _, err := strconv.ParseUint(number, 10, 63); err == nil {
		var o wooOrder
		err := c.get(ctx, "/wp-json/wc/v3/orders/"+number, url.Values{"_fields": {orderFields}}, &o)
		switch {
		case err == nil && shop.NormalizeNumber(o.Number) == number:
			return []shop.Order{o.order()}, nil
		case err != nil && !errors.Is(err, errNotFound):
			return nil, err
		}
	}
	var list []wooOrder
	q := url.Values{"search": {number}, "per_page": {"10"}, "_fields": {orderFields}}
	if err := c.get(ctx, "/wp-json/wc/v3/orders", q, &list); err != nil {
		return nil, err
	}
	return orders(list), nil
}

// OrdersByEmail searches the shop for the address (WooCommerce's order search
// covers billing fields) and returns what it finds, newest first; shop.Lookup
// keeps only orders whose billing email is exactly the address.
func (c *Client) OrdersByEmail(ctx context.Context, email string, limit int) ([]shop.Order, error) {
	var list []wooOrder
	q := url.Values{"search": {email}, "per_page": {strconv.Itoa(min(4*limit, 20))}, "orderby": {"date"}, "order": {"desc"}, "_fields": {orderFields}}
	if err := c.get(ctx, "/wp-json/wc/v3/orders", q, &list); err != nil {
		return nil, err
	}
	return orders(list), nil
}

// Track reads the Shipment Tracking extension's trackings for the order. A
// shop without the extension answers 404 (no such route): no tracking.
func (c *Client) Track(ctx context.Context, o *shop.Order) error {
	var ts []wooTracking
	err := c.get(ctx, "/wp-json/wc-shipment-tracking/v3/orders/"+url.PathEscape(o.ID)+"/shipment-trackings", nil, &ts)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, t := range ts {
		s := packet.Shipment{
			Carrier:        first(t.CustomTrackingProvider, t.TrackingProvider),
			TrackingNumber: t.TrackingNumber,
			TrackingURL:    first(t.CustomTrackingLink, t.TrackingLink),
			ShippedAt:      parseTime(string(t.DateShipped)),
		}
		if s.TrackingNumber != "" || s.TrackingURL != "" {
			o.Shipments = append(o.Shipments, s)
		}
	}
	if len(o.Shipments) > 0 && o.Status == packet.OrderProcessing {
		o.Status = packet.OrderShipped
	}
	return nil
}

// orderFields is all the client reads of an order (_fields, WordPress REST):
// the billing email only for the buyer check, never the address or phone.
const orderFields = "id,number,status,date_created_gmt,billing.email,line_items.name,line_items.quantity,shipping_lines.method_title"

type wooOrder struct {
	ID             json.Number `json:"id"`
	Number         string      `json:"number"`
	Status         string      `json:"status"`
	DateCreatedGMT string      `json:"date_created_gmt"`
	Billing        struct {
		Email string `json:"email"`
	} `json:"billing"`
	LineItems []struct {
		Name     string      `json:"name"`
		Quantity json.Number `json:"quantity"`
	} `json:"line_items"`
	ShippingLines []struct {
		MethodTitle string `json:"method_title"`
	} `json:"shipping_lines"`
}

func (w wooOrder) order() shop.Order {
	o := shop.Order{ID: w.ID.String(), Email: w.Billing.Email}
	o.Number = first(w.Number, w.ID.String())
	o.ShopStatus = w.Status
	o.Status = status(w.Status)
	if w.DateCreatedGMT != "" {
		o.PlacedAt = parseTime(w.DateCreatedGMT + "Z")
	}
	for _, li := range w.LineItems {
		q, _ := li.Quantity.Int64()
		o.Items = append(o.Items, packet.OrderItem{Name: li.Name, Quantity: int(q)})
	}
	var methods []string
	for _, s := range w.ShippingLines {
		if s.MethodTitle != "" {
			methods = append(methods, s.MethodTitle)
		}
	}
	o.ShippingMethod = strings.Join(methods, ", ")
	return o
}

func orders(list []wooOrder) []shop.Order {
	out := make([]shop.Order, 0, len(list))
	for _, w := range list {
		out = append(out, w.order())
	}
	return out
}

// status maps WooCommerce's order statuses to the shared ones. "completed"
// means fulfilled in WooCommerce: shipped, not known to be delivered.
// Statuses added by plugins keep their word in ShopStatus; the common
// "shipped" and "delivered" ones are recognised.
func status(s string) string {
	switch strings.TrimPrefix(s, "wc-") {
	case "pending", "checkout-draft":
		return packet.OrderPendingPayment
	case "processing":
		return packet.OrderProcessing
	case "on-hold":
		return packet.OrderOnHold
	case "completed", "shipped":
		return packet.OrderShipped
	case "partial-shipped", "partially-shipped":
		return packet.OrderPartlyShipped
	case "delivered":
		return packet.OrderDelivered
	case "cancelled":
		return packet.OrderCancelled
	case "refunded":
		return packet.OrderRefunded
	case "failed":
		return packet.OrderFailed
	}
	return packet.OrderUnknown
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
	if err := json.Unmarshal(b, &n); err != nil {
		return nil // anything else: no date
	}
	*f = flex(n.String())
	return nil
}

// parseTime reads RFC 3339, a plain date, or Unix seconds.
func parseTime(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z", "2006-01-02"} {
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
		if errors.Is(err, egress.ErrBlockedHost) {
			return egress.ErrBlockedHost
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
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return fmt.Errorf("%w: %v", errNotFound, e)
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return fmt.Errorf("%w: %v", connect.ErrNeedsReconnect, e)
		case resp.StatusCode == http.StatusTooManyRequests:
			if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
				e.After = time.Duration(s) * time.Second
			}
		}
		return e
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("woocommerce: the shop's answer is not what WooCommerce sends (is %s a WooCommerce shop?): %w", c.base, err)
	}
	return nil
}
