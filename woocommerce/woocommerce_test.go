package woocommerce

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// fakeShop serves the made-up answers in testdata as a WooCommerce shop at
// https://shop.example.com would.
type fakeShop struct {
	mu       sync.Mutex
	requests []*http.Request
	status   int // when set, every answer has this status
	body     string
	tracking bool // the Shipment Tracking extension is installed
}

func (f *fakeShop) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	send := func(status int, file string) {
		b, err := os.ReadFile("testdata/" + file)
		if err != nil {
			panic(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(b)
	}
	if f.status != 0 {
		if f.status == http.StatusFound {
			w.Header().Set("Location", "https://www.shop.example.com/wp-json/wc/v3/orders?secret=x")
		}
		if f.status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(f.status)
		w.Write([]byte(f.body))
		return
	}
	q := r.URL.Query()
	switch p := r.URL.Path; {
	case p == "/wp-json/wc/v3/orders/4417":
		send(200, "order-4417.json")
	case p == "/wp-json/wc/v3/orders/4420":
		send(200, "order-4420.json")
	case p == "/wp-json/wc/v3/orders/101":
		send(200, "order-101-sequential.json")
	case strings.HasPrefix(p, "/wp-json/wc/v3/orders/"):
		send(404, "error-invalid-id.json")
	case p == "/wp-json/wc/v3/orders" && q.Get("search") == "jonas.k@example.com":
		send(200, "search-jonas.json")
	case p == "/wp-json/wc/v3/orders" && q.Get("search") == "101":
		send(200, "search-101.json")
	case p == "/wp-json/wc/v3/orders":
		w.Write([]byte("[]"))
	case p == "/wp-json/wc-shipment-tracking/v3/orders/4417/shipment-trackings" && f.tracking:
		send(200, "trackings-4417.json")
	case strings.HasPrefix(p, "/wp-json/wc-shipment-tracking/") && f.tracking:
		w.Write([]byte("[]"))
	default:
		send(404, "error-no-route.json")
	}
}

func newShop(t *testing.T, f *fakeShop) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	// The test certificate is for example.com; dial the test server for any
	// name, keeping TLS verification on.
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	tr.TLSClientConfig.ServerName = "example.com"
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c, err := New(connect.Account{Provider: connect.WooCommerce, BaseURL: "https://shop.example.com/", ConsumerKey: "ck_test", ConsumerSecret: "cs_test"}, WithHTTPClient(hc))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func lookup(t *testing.T, c *Client, req packet.OrderLookupRequested) packet.OrderLookup {
	t.Helper()
	got, err := c.LookupOrder(context.Background(), req, shop.LookupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestShippedWithTracking(t *testing.T) {
	f := &fakeShop{tracking: true}
	got := lookup(t, newShop(t, f), packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "#4417"})
	if got.Match != packet.OrderMatch || got.Order == nil {
		t.Fatalf("%+v", got)
	}
	o := got.Order
	if o.Number != "4417" || o.Status != packet.StatusShipped || o.StatusCode != "processing" || len(o.Items) != 2 || o.Items[0].SKU != "SKU-WOOL" ||
		o.Currency != "EUR" || o.GrandTotal != "49.00" || o.CustomerFirstName != "Jonas" || o.Tracking != "included" {
		t.Errorf("%+v", o)
	}
	if len(o.Shipments) != 1 || o.Shipments[0].ShippedAt.Format("2006-01-02") != "2026-12-02" {
		t.Fatalf("%+v", o.Shipments)
	}
	tr := o.Shipments[0].Tracks[0]
	if tr.Carrier != "An Post" || tr.CarrierCode != "an-post" || tr.Number != "CP123456789IE" || tr.URL != "https://track.example/CP123456789IE" {
		t.Errorf("%+v", tr)
	}
	if o.PlacedAt.Format("2006-01-02T15:04Z07:00") != "2026-12-01T10:12Z" {
		t.Errorf("placed %v", o.PlacedAt)
	}
}

// Every request is a GET with the key in Basic auth, never in the URL.
func TestOnlyReadsKeyNeverInURL(t *testing.T) {
	f := &fakeShop{tracking: true}
	c := newShop(t, f)
	lookup(t, c, packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "4417"})
	lookup(t, c, packet.OrderLookupRequested{Email: "jonas.k@example.com"})
	if err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.requests) < 4 {
		t.Fatalf("%d requests", len(f.requests))
	}
	for _, r := range f.requests {
		if r.Method != http.MethodGet {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if u, p, ok := r.BasicAuth(); !ok || u != "ck_test" || p != "cs_test" {
			t.Errorf("%s: no basic auth", r.URL.Path)
		}
		if strings.Contains(r.URL.RawQuery, "ck_test") || strings.Contains(r.URL.RawQuery, "cs_test") || r.URL.Query().Has("consumer_key") {
			t.Errorf("key in the query: %s", r.URL.RawQuery)
		}
		if strings.HasPrefix(r.URL.Path, "/wp-json/wc/v3/orders") && strings.Contains(r.URL.Query().Get("_fields"), "billing.address") {
			t.Errorf("asks for the address")
		}
	}
}

func TestNotYetShippedNoExtension(t *testing.T) {
	got := lookup(t, newShop(t, &fakeShop{}), packet.OrderLookupRequested{Email: "mila@example.com", OrderNumber: "4420"})
	if got.Match != packet.OrderMatch || got.Order.Status != packet.StatusOnHold || len(got.Order.Shipments) != 0 || got.Order.Tracking != "" {
		t.Fatalf("%+v", got)
	}
}

func TestNotFound(t *testing.T) {
	got := lookup(t, newShop(t, &fakeShop{}), packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "9999"})
	if got.Match != packet.OrderNotFound || got.Order != nil {
		t.Fatalf("%+v", got)
	}
}

// Order 4420 is mila's: asked by jonas, nothing about it comes back, and its
// tracking is not even read.
func TestOtherCustomersOrderLeaksNothing(t *testing.T) {
	f := &fakeShop{tracking: true}
	got := lookup(t, newShop(t, f), packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "4420"})
	if got.Match != packet.OrderEmailMismatch || got.Order != nil {
		t.Fatalf("%+v", got)
	}
	raw, _ := json.Marshal(got)
	for _, leak := range []string{"apron", "mila", "on-hold", "Courier"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("leaks %q: %s", leak, raw)
		}
	}
	for _, r := range f.requests {
		if strings.Contains(r.URL.Path, "shipment-trackings") {
			t.Error("read tracking of another customer's order")
		}
	}
}

// By email: the newest order among exact billing emails (not not.jonas.k@),
// and how many the asker has.
func TestSeveralOrdersByEmail(t *testing.T) {
	got := lookup(t, newShop(t, &fakeShop{tracking: true}), packet.OrderLookupRequested{Email: "Jonas.K@example.com"})
	if got.Match != packet.OrderMatch || got.OrdersForEmail != 2 || got.Order.Number != "4501" {
		t.Fatalf("%+v", got)
	}
}

// A plugin numbers orders itself: id 101 is order SO-77, and order 101 is id
// 388. Asking for 101 finds order 101, not id 101.
func TestSequentialNumbersPlugin(t *testing.T) {
	got := lookup(t, newShop(t, &fakeShop{}), packet.OrderLookupRequested{Email: "ana@example.com", OrderNumber: "101"})
	if got.Match != packet.OrderMatch || got.Order.Number != "101" || got.Order.Items[0].Name != "Cups" {
		t.Fatalf("%+v", got)
	}
}

func TestErrors(t *testing.T) {
	ctx := context.Background()
	b, _ := os.ReadFile("testdata/error-cannot-view.json")
	c := newShop(t, &fakeShop{status: 401, body: string(b)})
	err := c.Check(ctx)
	if !errors.Is(err, connect.ErrNeedsReconnect) || !strings.Contains(err.Error(), "woocommerce_rest_cannot_view") || strings.Contains(err.Error(), "cs_test") {
		t.Errorf("401: %v", err)
	}
	_, err = newShop(t, &fakeShop{status: 429}).OrdersByEmail(ctx, "a@b.co")
	var rl interface{ RateLimited() bool }
	if !errors.As(err, &rl) || !rl.RateLimited() {
		t.Errorf("429: %v", err)
	}
	_, err = newShop(t, &fakeShop{status: 503}).OrdersByEmail(ctx, "a@b.co")
	var tmp interface{ Temporary() bool }
	if !errors.As(err, &tmp) || !tmp.Temporary() {
		t.Errorf("503: %v", err)
	}
	err = newShop(t, &fakeShop{status: 302}).Check(ctx)
	var re *egress.RedirectError
	if !errors.As(err, &re) || re.Location != "https://www.shop.example.com/wp-json/wc/v3/orders" {
		t.Errorf("302: %v", err)
	}
	err = newShop(t, &fakeShop{status: 200, body: "<html>WordPress</html>"}).Check(ctx)
	if !errors.Is(err, ErrNotAShop) {
		t.Errorf("not woo: %v", err)
	}
}

func TestNewRefusesBadAccounts(t *testing.T) {
	for _, a := range []connect.Account{
		{Provider: connect.WooCommerce, BaseURL: "http://shop.example.com", ConsumerKey: "k", ConsumerSecret: "s"},
		{Provider: connect.WooCommerce, BaseURL: "https://10.0.0.5", ConsumerKey: "k", ConsumerSecret: "s"},
		{Provider: connect.WooCommerce, BaseURL: "https://localhost", ConsumerKey: "k", ConsumerSecret: "s"},
		{Provider: connect.WooCommerce, BaseURL: "https://shop.example.com:8443", ConsumerKey: "k", ConsumerSecret: "s"},
		{Provider: connect.WooCommerce, BaseURL: "https://shop.example.com"},
		{Provider: connect.Shopify, BaseURL: "https://shop.example.com", ConsumerKey: "k", ConsumerSecret: "s"},
	} {
		if _, err := New(a); err == nil {
			t.Errorf("%+v accepted", a)
		}
	}
	if _, err := New(connect.Account{Provider: connect.WooCommerce, BaseURL: "https://shop.example.com"}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("no key: %v", err)
	}
}

func TestNotSupported(t *testing.T) {
	c := newShop(t, &fakeShop{})
	if _, err := c.LowStock(context.Background(), packet.StockRequested{}, shop.StockOptions{}); !errors.Is(err, shop.ErrNotSupported) {
		t.Error(err)
	}
	if _, err := c.Customer(context.Background(), packet.CustomerLookupRequested{Email: "a@b.co"}); !errors.Is(err, shop.ErrNotSupported) {
		t.Error(err)
	}
}
