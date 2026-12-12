// Package shopify reads orders from a Shopify store over the GraphQL Admin
// API and registers as the "shopify" shop provider.
//
// Access, without any review by Shopify: the store owner creates an app for
// their own store in Shopify's Dev Dashboard, gives it the read_orders scope
// and access to customer data, installs it, and hands over the app's client
// id and secret (APIKey, APISecret). The client gets an Admin API token with
// the client credentials grant, which works only when the app and the store
// belong to the same Shopify organization, and keeps it in memory until it
// expires (24 hours). A custom app created in the store admin before 2026 has
// a fixed Admin API access token instead (AccessToken); Shopify keeps those
// working.
//
// Read-only: the client sends only GraphQL queries (no mutation is ever
// built) and refuses a token that carries any write_ scope, so even a
// mistake here could not change the store.
//
// Sources (fetched 2026-12-11): shopify.dev/docs/apps/launch/distribution,
// shopify.dev/docs/apps/build/authentication-authorization/access-tokens,
// shopify.dev/docs/apps/build/authentication-authorization/client-credentials-grant,
// shopify.dev/docs/api/usage/access-scopes, shopify.dev/changelog (API
// version 2026-10).
package shopify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// APIVersion is the Admin API version the client asks for: the latest
// stable one on 2026-12-11 (shopify.dev/changelog).
const APIVersion = "2026-10"

// Scope is the one access scope the client needs.
const Scope = "read_orders"

func init() {
	shop.Register(connect.Shopify, func(_ context.Context, a connect.Account) (shop.Shop, error) {
		return New(a)
	})
}

const maxBody = 4 << 20

var storeRE = regexp.MustCompile(`^https://[a-z0-9][a-z0-9-]{0,62}\.myshopify\.com$`)

// StoreURL turns what a store owner types (my-shop, my-shop.myshopify.com,
// https://my-shop.myshopify.com/admin) into https://my-shop.myshopify.com.
// A store's own domain (shop.example.com) is not accepted: the Admin API is
// on the myshopify.com address.
func StoreURL(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if !strings.Contains(s, ".") {
		s += ".myshopify.com"
	}
	u := "https://" + s
	if !storeRE.MatchString(u) {
		return "", fmt.Errorf("shopify: %q is not a store's myshopify.com address", raw)
	}
	return u, nil
}

// Client is one Shopify store.
type Client struct {
	store  string // https://<name>.myshopify.com
	fixed  string // a fixed Admin API access token, or ""
	id     string // Dev Dashboard app client id
	secret string
	http   *http.Client
	now    func() time.Time
}

// Option changes a Client.
type Option func(*Client)

// WithHTTPClient replaces the egress client (tests).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a client for a resolved shopify account: StoreURL and either
// APIKey + APISecret (client credentials) or AccessToken.
func New(a connect.Account, opts ...Option) (*Client, error) {
	if a.Provider != connect.Shopify {
		return nil, fmt.Errorf("shopify: account provider is %q", a.Provider)
	}
	store, err := StoreURL(a.StoreURL)
	if err != nil {
		return nil, err
	}
	c := &Client{store: store, fixed: a.AccessToken, id: a.APIKey, secret: a.APISecret, http: egress.Client(egress.Options{}), now: time.Now}
	if c.fixed == "" && (c.id == "" || c.secret == "") {
		return nil, fmt.Errorf("shopify: %w: the app's client id and secret are missing", connect.ErrNeedsReconnect)
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// ---- tokens ----

type cached struct {
	token  string
	expiry time.Time
}

var (
	tokensMu sync.Mutex
	tokens   = map[string]cached{} // store + client id → token
)

func (c *Client) cacheKey() string { return c.store + "\x00" + c.id }

// token returns an Admin API token: the fixed one, or one from the client
// credentials grant, reused until five minutes before it expires.
func (c *Client) token(ctx context.Context) (string, error) {
	if c.fixed != "" {
		return c.fixed, nil
	}
	tokensMu.Lock()
	t, ok := tokens[c.cacheKey()]
	tokensMu.Unlock()
	if ok && c.now().Before(t.expiry) {
		return t.token, nil
	}
	form := url.Values{"client_id": {c.id}, "client_secret": {c.secret}, "grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.store+"/admin/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	body, err := c.do(req)
	if err != nil {
		var e *Error
		if errors.As(err, &e) && (e.Status == http.StatusBadRequest || e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden) {
			return "", fmt.Errorf("%w: Shopify refused the app's client id and secret (%v)", connect.ErrNeedsReconnect, e)
		}
		return "", err
	}
	var tr struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil || tr.AccessToken == "" {
		return "", fmt.Errorf("shopify: no token in Shopify's answer")
	}
	if err := ReadOnly(strings.Split(tr.Scope, ",")); err != nil {
		return "", err
	}
	life := time.Duration(tr.ExpiresIn) * time.Second
	if life <= 0 {
		life = time.Hour
	}
	tokensMu.Lock()
	tokens[c.cacheKey()] = cached{token: tr.AccessToken, expiry: c.now().Add(life - 5*time.Minute)}
	tokensMu.Unlock()
	return tr.AccessToken, nil
}

func (c *Client) forget() {
	tokensMu.Lock()
	delete(tokens, c.cacheKey())
	tokensMu.Unlock()
}

// ErrNoReadOrders means the app was not given the read_orders scope.
var ErrNoReadOrders = errors.New("shopify: the app does not have the read_orders scope")

// ReadOnly checks granted scopes: read_orders must be there, and no write_
// scope may be.
func ReadOnly(scopes []string) error {
	var have bool
	for _, s := range scopes {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "write_") {
			return fmt.Errorf("%w (%s)", shop.ErrWriteAccess, s)
		}
		if s == Scope || s == "read_all_orders" {
			have = true
		}
	}
	if !have {
		return ErrNoReadOrders
	}
	return nil
}

// Check gets a token and reads the scopes the app was granted, for a host to
// call before it saves the account: read_orders and nothing that writes.
func (c *Client) Check(ctx context.Context) error {
	var d struct {
		CurrentAppInstallation struct {
			AccessScopes []struct {
				Handle string `json:"handle"`
			} `json:"accessScopes"`
		} `json:"currentAppInstallation"`
	}
	if err := c.query(ctx, scopesQuery, nil, &d); err != nil {
		return err
	}
	var hs []string
	for _, s := range d.CurrentAppInstallation.AccessScopes {
		hs = append(hs, s.Handle)
	}
	return ReadOnly(hs)
}

// ---- orders ----

const scopesQuery = `query { currentAppInstallation { accessScopes { handle } } }`

const ordersQuery = `query Orders($q: String!, $n: Int!) {
  orders(first: $n, query: $q, sortKey: CREATED_AT, reverse: true) {
    nodes {
      id name email createdAt cancelledAt displayFinancialStatus displayFulfillmentStatus
      shippingLine { title }
      lineItems(first: 20) { nodes { name quantity } }
      fulfillments(first: 10) {
        status displayStatus createdAt estimatedDeliveryAt deliveredAt
        trackingInfo(first: 5) { company number url }
      }
    }
  }
}`

// OrdersByNumber searches by order name. Store owners can give names a
// prefix or suffix, and customers write them with or without #, so both
// forms are asked for; shop.Lookup keeps only the exact number.
func (c *Client) OrdersByNumber(ctx context.Context, number string) ([]shop.Order, error) {
	q := fmt.Sprintf("name:%s OR name:%s", quote("#"+number), quote(number))
	return c.orders(ctx, q, 5)
}

// OrdersByEmail searches by the order's email, newest first.
func (c *Client) OrdersByEmail(ctx context.Context, email string, limit int) ([]shop.Order, error) {
	return c.orders(ctx, "email:"+quote(email), min(4*limit, 20))
}

// Track: tracking comes with the order.
func (c *Client) Track(context.Context, *shop.Order) error { return nil }

// quote makes a search value one term: Shopify's search syntax takes a
// double-quoted string, with \ and " escaped.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

type gqlOrder struct {
	ID                       string     `json:"id"`
	Name                     string     `json:"name"`
	Email                    string     `json:"email"`
	CreatedAt                *time.Time `json:"createdAt"`
	CancelledAt              *time.Time `json:"cancelledAt"`
	DisplayFinancialStatus   string     `json:"displayFinancialStatus"`
	DisplayFulfillmentStatus string     `json:"displayFulfillmentStatus"`
	ShippingLine             *struct {
		Title string `json:"title"`
	} `json:"shippingLine"`
	LineItems struct {
		Nodes []struct {
			Name     string `json:"name"`
			Quantity int    `json:"quantity"`
		} `json:"nodes"`
	} `json:"lineItems"`
	Fulfillments []struct {
		Status              string     `json:"status"`
		DisplayStatus       string     `json:"displayStatus"`
		CreatedAt           *time.Time `json:"createdAt"`
		EstimatedDeliveryAt *time.Time `json:"estimatedDeliveryAt"`
		DeliveredAt         *time.Time `json:"deliveredAt"`
		TrackingInfo        []struct {
			Company string `json:"company"`
			Number  string `json:"number"`
			URL     string `json:"url"`
		} `json:"trackingInfo"`
	} `json:"fulfillments"`
}

func (c *Client) orders(ctx context.Context, q string, n int) ([]shop.Order, error) {
	var d struct {
		Orders struct {
			Nodes []gqlOrder `json:"nodes"`
		} `json:"orders"`
	}
	if err := c.query(ctx, ordersQuery, map[string]any{"q": q, "n": n}, &d); err != nil {
		return nil, err
	}
	out := make([]shop.Order, 0, len(d.Orders.Nodes))
	for _, g := range d.Orders.Nodes {
		out = append(out, g.order())
	}
	return out, nil
}

func (g gqlOrder) order() shop.Order {
	o := shop.Order{ID: g.ID, Email: g.Email}
	o.Number = strings.TrimPrefix(g.Name, "#")
	o.PlacedAt = g.CreatedAt
	o.ShopStatus = g.DisplayFulfillmentStatus
	if g.ShippingLine != nil {
		o.ShippingMethod = g.ShippingLine.Title
	}
	for _, li := range g.LineItems.Nodes {
		o.Items = append(o.Items, packet.OrderItem{Name: li.Name, Quantity: li.Quantity})
	}
	delivered, live := 0, 0
	for _, f := range g.Fulfillments {
		switch f.Status {
		case "CANCELLED", "ERROR", "FAILURE":
			continue
		}
		live++
		if f.DeliveredAt != nil || f.DisplayStatus == "DELIVERED" {
			delivered++
		}
		base := packet.Shipment{ShippedAt: f.CreatedAt, EstimatedDelivery: f.EstimatedDeliveryAt, DeliveredAt: f.DeliveredAt}
		if len(f.TrackingInfo) == 0 {
			o.Shipments = append(o.Shipments, base)
		}
		for _, t := range f.TrackingInfo {
			s := base
			s.Carrier, s.TrackingNumber, s.TrackingURL = t.Company, t.Number, t.URL
			o.Shipments = append(o.Shipments, s)
		}
	}
	o.Status = status(g, live, delivered)
	return o
}

// status maps Shopify's display statuses to the shared ones.
func status(g gqlOrder, fulfilled, delivered int) string {
	switch {
	case g.CancelledAt != nil:
		return packet.OrderCancelled
	case g.DisplayFinancialStatus == "REFUNDED":
		return packet.OrderRefunded
	}
	switch g.DisplayFulfillmentStatus {
	case "FULFILLED":
		if fulfilled > 0 && delivered == fulfilled {
			return packet.OrderDelivered
		}
		return packet.OrderShipped
	case "PARTIALLY_FULFILLED":
		return packet.OrderPartlyShipped
	case "ON_HOLD":
		return packet.OrderOnHold
	case "UNFULFILLED", "OPEN", "IN_PROGRESS", "SCHEDULED", "PENDING_FULFILLMENT", "REQUEST_DECLINED":
		if g.DisplayFinancialStatus == "PENDING" {
			return packet.OrderPendingPayment
		}
		return packet.OrderProcessing
	}
	return packet.OrderUnknown
}

// ---- transport ----

// Error is a failed request. It never holds the token or the query.
type Error struct {
	Status int
	Code   string // GraphQL error code, e.g. THROTTLED, ACCESS_DENIED
	After  time.Duration
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("shopify: %s (HTTP %d)", e.Code, e.Status)
	}
	return fmt.Sprintf("shopify: HTTP %d", e.Status)
}

// Temporary: Shopify failed; try later.
func (e *Error) Temporary() bool { return e.Status >= 500 }

// RateLimited: Shopify is throttling (HTTP 429 or a THROTTLED query).
func (e *Error) RateLimited() bool {
	return e.Status == http.StatusTooManyRequests || e.Code == "THROTTLED"
}

// ErrCustomerData means the app may not read customers' details (an order's
// email): the store owner turns on access to protected customer data for the
// app in the Dev Dashboard. Shopify requires it of every custom app created
// from 2026-12-10.
var ErrCustomerData = errors.New("shopify: the app has no access to customer data; turn it on for the app in Shopify's Dev Dashboard")

func (c *Client) query(ctx context.Context, q string, vars map[string]any, into any) error {
	for attempt := 0; ; attempt++ {
		err := c.queryOnce(ctx, q, vars, into)
		var e *Error
		// A token from the grant can be revoked before it expires: get a
		// new one once.
		if attempt == 0 && c.fixed == "" && errors.As(err, &e) && e.Status == http.StatusUnauthorized {
			c.forget()
			continue
		}
		if errors.As(err, &e) && e.Status == http.StatusUnauthorized {
			c.forget()
			return fmt.Errorf("%w: %v", connect.ErrNeedsReconnect, e)
		}
		return err
	}
}

func (c *Client) queryOnce(ctx context.Context, q string, vars map[string]any, into any) error {
	tok, err := c.token(ctx)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(map[string]any{"query": q, "variables": vars})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.store+"/admin/api/"+APIVersion+"/graphql.json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Shopify-Access-Token", tok)
	body, err := c.do(req)
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			switch e.Status {
			case http.StatusForbidden, http.StatusPaymentRequired, http.StatusLocked, http.StatusNotFound:
				// Not allowed, store frozen or locked, or no such store.
				return fmt.Errorf("%w: %v", connect.ErrNeedsReconnect, e)
			}
		}
		return err
	}
	var r struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Extensions struct {
				Code string `json:"code"`
			} `json:"extensions"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return fmt.Errorf("shopify: the answer is not GraphQL")
	}
	if len(r.Errors) > 0 {
		code := r.Errors[0].Extensions.Code
		switch code {
		case "ACCESS_DENIED":
			return fmt.Errorf("%w: %w", connect.ErrNeedsReconnect, ErrCustomerData)
		case "THROTTLED":
			return &Error{Status: http.StatusOK, Code: code, After: 2 * time.Second}
		}
		if code == "" {
			code = "GRAPHQL_ERROR"
		}
		return &Error{Status: http.StatusOK, Code: code}
	}
	if err := json.Unmarshal(r.Data, into); err != nil {
		return fmt.Errorf("shopify: unexpected answer")
	}
	return nil
}

// do sends a request and returns the body of a 2xx answer, or an *Error.
func (c *Client) do(req *http.Request) ([]byte, error) {
	req.Header.Set("User-Agent", "flowdsl-integrations (+https://flowdsl.com)")
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("shopify: %w", err)
	}
	if err := egress.CheckRedirect(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	body, err := egress.ReadBody(resp, maxBody)
	if err != nil {
		return nil, fmt.Errorf("shopify: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		e := &Error{Status: resp.StatusCode}
		if s, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil {
			e.After = time.Duration(s * float64(time.Second))
		}
		return nil, e
	}
	return body, nil
}
