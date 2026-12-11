package magento

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

var ctx = context.Background()

func lookup(t *testing.T, c *Client, email, number string, links map[string]string) packet.OrderLookup {
	t.Helper()
	res, err := c.LookupOrder(ctx, packet.OrderLookupRequested{Email: email, OrderNumber: number}, shop.LookupOptions{TrackingLinks: links})
	if err != nil {
		t.Fatalf("LookupOrder(%s, %s): %v", email, number, err)
	}
	return res
}

func TestOrderFoundAndShipped(t *testing.T) {
	f := newFakeStore(t)
	c := f.client(t)
	res := lookup(t, c, "Jonas.K@example.com ", "#000000145", map[string]string{"ups": "https://carrier.example/track?n={number}"})
	if res.Match != packet.OrderMatch || res.LookedUpBy != "orderNumber" || res.Order == nil {
		t.Fatalf("lookup %+v", res)
	}
	o := res.Order
	if o.Number != "000000145" || o.Status != packet.StatusShipped || o.StatusCode != "complete" || o.Currency != "EUR" || o.GrandTotal != "89.9" {
		t.Errorf("order %+v", o)
	}
	if o.StoreCode != "default" || o.StoreName != "Default Store View" || o.CustomerFirstName != "Jonas" || o.Tracking != "included" {
		t.Errorf("store/name/tracking %+v", o)
	}
	if len(o.Items) != 2 || o.Items[1].SKU != "BEAN-1K" || o.Items[1].Price != "49.99" || o.Items[0].QtyShipped != 2 {
		t.Errorf("items %+v", o.Items)
	}
	if len(o.Shipments) != 1 || len(o.Shipments[0].Tracks) != 1 {
		t.Fatalf("shipments %+v", o.Shipments)
	}
	tr := o.Shipments[0].Tracks[0]
	if tr.Carrier != "United Parcel Service" || tr.CarrierCode != "ups" || tr.Number != "1Z999AA10123456784" || tr.URL != "https://carrier.example/track?n=1Z999AA10123456784" {
		t.Errorf("track %+v", tr)
	}
	if !o.Shipments[0].ShippedAt.Equal(time.Date(2026, 12, 3, 9, 12, 0, 0, time.UTC)) {
		t.Errorf("shippedAt %v", o.Shipments[0].ShippedAt)
	}
	// Nothing private reaches the packet.
	raw, _ := json.Marshal(res)
	for _, s := range []string{"Secret street", "telephone", "4242", "Private", "checkmo"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("packet contains %q: %s", s, raw)
		}
	}
	for _, m := range f.methods {
		if m != http.MethodGet {
			t.Errorf("sent %s", m)
		}
	}
	if f.guests != 0 {
		t.Errorf("%d requests failed the signature check", f.guests)
	}
}

func TestOrderOfAnotherEmailIsNotShared(t *testing.T) {
	c := newFakeStore(t).client(t)
	res := lookup(t, c, "jonas.k@example.com", "000000146", nil)
	if res.Match != packet.OrderEmailMismatch || res.Order != nil {
		t.Fatalf("mismatch %+v", res)
	}
	// A short number is matched only among the asker's own orders.
	res = lookup(t, c, "jonas.k@example.com", "146", nil)
	if res.Match != packet.OrderNotFound || res.Order != nil {
		t.Fatalf("short number of someone else's order: %+v", res)
	}
	// Near misses are not "the same email".
	for _, e := range []string{"jonask@example.com", "jonas.k+shop@example.com", "jonas.k@example.co"} {
		if res := lookup(t, c, e, "000000145", nil); res.Match != packet.OrderEmailMismatch || res.Order != nil {
			t.Errorf("%s: %+v", e, res)
		}
	}
}

func TestOrderNotFound(t *testing.T) {
	c := newFakeStore(t).client(t)
	for _, n := range []string{"999999999", "x'; DROP", "../../admin"} {
		if res := lookup(t, c, "jonas.k@example.com", n, nil); res.Match != packet.OrderNotFound || res.Order != nil || res.OrderNumber != n {
			t.Errorf("%q: %+v", n, res)
		}
	}
	if res := lookup(t, c, "nobody@example.com", "", nil); res.Match != packet.OrderNotFound || res.OrdersForEmail != 0 {
		t.Errorf("no orders: %+v", res)
	}
}

func TestShortNumberAndNewestByEmail(t *testing.T) {
	c := newFakeStore(t).client(t)
	res := lookup(t, c, "jonas.k@example.com", "145", nil)
	if res.Match != packet.OrderMatch || res.Order.Number != "000000145" {
		t.Fatalf("short number: %+v", res)
	}
	res = lookup(t, c, "jonas.k@example.com", "", nil)
	if res.Match != packet.OrderMatch || res.LookedUpBy != "email" || res.Order.Number != "000000151" || res.OrdersForEmail != 2 {
		t.Fatalf("newest: %+v", res)
	}
	if res.Order.Status != packet.StatusProcessing || len(res.Order.Shipments) != 0 {
		t.Errorf("unshipped: %+v", res.Order)
	}
}

func TestSameNumberInTwoStoreViews(t *testing.T) {
	c := newFakeStore(t).client(t)
	res := lookup(t, c, "bernd@example.ch", "000000150", nil)
	if res.Match != packet.OrderMatch || res.Order.Currency != "CHF" || res.Order.StoreCode != "ch_de" || res.Order.StoreName != "Deutsch (Schweiz)" || res.Order.GrandTotal != "54.5" {
		t.Fatalf("swiss order: %+v", res.Order)
	}
	if res.Order.Items[0].Name != "Kaffeebohnen 1 kg" || res.Order.Shipments[0].Tracks[0].Carrier != "Swiss Post" || res.Order.Shipments[0].Tracks[0].URL != "" {
		t.Errorf("swiss order details: %+v", res.Order)
	}
	res = lookup(t, c, "anna@example.com", "000000150", nil)
	if res.Match != packet.OrderMatch || res.Order.Currency != "EUR" || len(res.Order.Items) != 1 {
		t.Fatalf("anna's order (the configurable's child is left out): %+v", res.Order)
	}
}

func TestTrackingNotAllowed(t *testing.T) {
	f := newFakeStore(t)
	f.denied[ResShipments] = true
	res := lookup(t, f.client(t), "jonas.k@example.com", "000000145", nil)
	if res.Match != packet.OrderMatch || res.Order.Tracking != "not_allowed" || len(res.Order.Shipments) != 0 || res.Order.Status != packet.StatusShipped {
		t.Fatalf("%+v", res.Order)
	}
}

func TestErrors(t *testing.T) {
	f := newFakeStore(t)
	f.denied[ResOrders] = true
	_, err := f.client(t).LookupOrder(ctx, packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "145"}, shop.LookupOptions{})
	var me *Error
	if !errors.Is(err, ErrNotAllowed) || !errors.Is(err, connect.ErrNotAllowed) || !errors.As(err, &me) || me.Resource != ResOrders {
		t.Fatalf("denied: %v", err)
	}
	if strings.Contains(err.Error(), csecret) || strings.Contains(err.Error(), "oauth_signature") || strings.Contains(err.Error(), "searchCriteria") {
		t.Errorf("error leaks: %v", err)
	}

	f = newFakeStore(t)
	f.badKeys = true
	if _, err := f.client(t).Check(ctx); !errors.Is(err, connect.ErrNeedsReconnect) || !errors.Is(err, ErrNothingAllowed) {
		t.Errorf("bad keys: %v", err)
	}

	f = newFakeStore(t)
	f.redirect = true
	_, err = f.client(t).LookupOrder(ctx, packet.OrderLookupRequested{Email: "jonas.k@example.com"}, shop.LookupOptions{})
	if !errors.Is(err, ErrRedirected) || !strings.Contains(err.Error(), "https://www.example.com/rest/V1/orders") || strings.Contains(err.Error(), "secret=1") || len(f.paths) != 1 {
		t.Errorf("redirect: %v (%d requests)", err, len(f.paths))
	}

	f = newFakeStore(t)
	f.throttle = 1
	if res := lookup(t, f.client(t), "jonas.k@example.com", "000000145", nil); res.Match != packet.OrderMatch {
		t.Errorf("after 429: %+v", res)
	}

	c := newFakeStore(t).client(t)
	if err := c.call(ctx, http.MethodPost, "/orders/11/cancel", nil, nil); err == nil || !strings.Contains(err.Error(), "only reads") {
		t.Errorf("POST: %v", err)
	}
	if _, err := c.LookupOrder(ctx, packet.OrderLookupRequested{Email: "a,b@example.com"}, shop.LookupOptions{}); err == nil {
		t.Error("a list of emails must be refused")
	}
}

func TestLowStockBySource(t *testing.T) {
	c := newFakeStore(t).client(t)
	res, err := c.LowStock(ctx, packet.StockRequested{AtOrBelow: 5}, shop.StockOptions{Attributes: []string{"supplier"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Inventory != "sources" || res.AtOrBelow != 5 || res.Truncated || len(res.Items) != 2 {
		t.Fatalf("%+v", res)
	}
	if it := res.Items[0]; it.SKU != "MUG-01" || it.Quantity != 0 || it.InStock || it.Source != "default" || it.Name != "Enamel mug" || it.Attributes["supplier"] != "Enamelworks" {
		t.Errorf("first: %+v", it)
	}
	if it := res.Items[1]; it.SKU != "BEAN-1K" || it.Quantity != 3 || !it.InStock || it.Attributes["supplier"] != "Roastery Nord" || it.Attributes["cost"] != "" {
		t.Errorf("second (only the asked attribute): %+v", it)
	}
	res, err = c.LowStock(ctx, packet.StockRequested{AtOrBelow: 50, SKUs: []string{"FILTER-2"}}, shop.StockOptions{MaxItems: 10})
	if err != nil || len(res.Items) != 1 || res.Items[0].SKU != "FILTER-2" {
		t.Errorf("one sku: %+v %v", res, err)
	}
	res, err = c.LowStock(ctx, packet.StockRequested{AtOrBelow: 50}, shop.StockOptions{MaxItems: 2})
	if err != nil || len(res.Items) != 2 || !res.Truncated {
		t.Errorf("max 2: %+v %v", res, err)
	}
}

func TestLowStockSingleStock(t *testing.T) {
	f := newFakeStore(t)
	f.noMSI = true
	res, err := f.client(t).LowStock(ctx, packet.StockRequested{AtOrBelow: 5}, shop.StockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Inventory != "single" || len(res.Items) != 2 || res.Items[0].SKU != "MUG-01" || res.Items[0].Name != "Enamel mug" || res.Items[1].Quantity != 3 {
		t.Fatalf("%+v", res)
	}
}

func TestCustomer(t *testing.T) {
	c := newFakeStore(t).client(t)
	res, err := c.Customer(ctx, packet.CustomerLookupRequested{Email: "BUYER@acme.example"})
	if err != nil || !res.Found || res.Customer.ID != "8" || res.Customer.CompanyID != "31" || res.Customer.GroupID != "2" || res.Customer.StoreCode != "default" {
		t.Fatalf("%+v %v", res, err)
	}
	res, _ = c.Customer(ctx, packet.CustomerLookupRequested{Email: "jonas.k@example.com"})
	raw, _ := json.Marshal(res)
	if !res.Found || res.Customer.CompanyID != "" || strings.Contains(string(raw), "Secret") || strings.Contains(string(raw), "1990") {
		t.Errorf("%s", raw)
	}
	if res, _ := c.Customer(ctx, packet.CustomerLookupRequested{Email: "nobody@example.com"}); res.Found || res.Customer != nil {
		t.Errorf("%+v", res)
	}
}

func TestCheck(t *testing.T) {
	f := newFakeStore(t)
	f.denied[ResCustomers] = true
	f.denied[ResShipments] = true
	a, err := f.client(t).Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(a.Resources, " ") != "Magento_Backend::store Magento_Catalog::products Magento_InventoryApi::source Magento_Sales::actions_view" {
		t.Errorf("resources %v", a.Resources)
	}
	if strings.Join(a.Capabilities, " ") != "orders stock" || a.Inventory != "sources" || len(a.StoreViews) != 2 || a.StoreViews[1].Code != "ch_de" {
		t.Errorf("access %+v", a)
	}
	f = newFakeStore(t)
	f.noMSI = true
	if a, err := f.client(t).Check(ctx); err != nil || a.Inventory != "single" || strings.Join(a.Capabilities, " ") != "orders stock customers" {
		t.Errorf("single stock: %+v %v", a, err)
	}
}

func TestBearerWhenOnlyAToken(t *testing.T) {
	f := newFakeStore(t)
	c := f.client(t, func(a *connect.Account) { a.ConsumerKey, a.ConsumerSecret, a.TokenSecret = "", "", "" })
	u, _ := url.Parse("https://example.com/rest/V1/orders")
	if got := c.authorization("GET", u); got != "Bearer "+atoken {
		t.Errorf("%q", got)
	}
}

func TestParseBaseURL(t *testing.T) {
	ok := map[string]string{
		"https://shop.example.com":                     "https://shop.example.com",
		"shop.example.com/":                            "https://shop.example.com",
		"https://Shop.Example.com:443/store/":          "https://shop.example.com/store",
		"https://shop.example.com:8443":                "https://shop.example.com:8443",
		"https://shop.example.com/rest/V1":             "https://shop.example.com",
		"https://shop.example.com/rest/default/V1/":    "https://shop.example.com",
		"https://shop.example.com/index.php/rest/all/": "https://shop.example.com/index.php",
	}
	for in, want := range ok {
		u, err := ParseBaseURL(in)
		if err != nil || u.String() != want {
			t.Errorf("%s: %v %v, want %s", in, u, err, want)
		}
	}
	for _, in := range []string{"", "http://shop.example.com", "https://user:pw@shop.example.com", "https://shop.example.com/?a=1", "https://shop.example.com/#x",
		"https://127.0.0.1", "https://[::1]", "https://localhost", "https://shop.localhost", "https://intranet", "ftp://shop.example.com", "https://shop.example.com/a/../b", "https://shop.example.com/a b"} {
		if _, err := ParseBaseURL(in); !errors.Is(err, ErrBadAddress) {
			t.Errorf("%q accepted (%v)", in, err)
		}
	}
	if _, err := New(connect.Account{Provider: connect.Magento, BaseURL: "https://shop.example.com", AccessToken: "x", ConsumerKey: "k", ConsumerSecret: "s"}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("missing token secret: %v", err)
	}
	if _, err := New(connect.Account{Provider: connect.Magento, BaseURL: "https://shop.example.com", AccessToken: "x", StoreCode: "../x"}); !errors.Is(err, ErrBadAddress) {
		t.Errorf("bad store code: %v", err)
	}
}

func TestStoreCodeInPath(t *testing.T) {
	c, _ := New(connect.Account{Provider: connect.Magento, BaseURL: "https://shop.example.com/index.php", AccessToken: "x", StoreCode: "ch_de"})
	if got := c.endpoint("/orders").String(); got != "https://shop.example.com/index.php/rest/ch_de/V1/orders" {
		t.Error(got)
	}
}

// The signature base string of OAuth Core 1.0 Appendix A.5.1 (the photos
// example), which RFC 5849 §3.4.1 keeps unchanged.
func TestBaseString(t *testing.T) {
	u, _ := url.Parse("http://photos.example.net/photos?file=vacation.jpg&size=original")
	got := BaseString("GET", u, map[string]string{
		"oauth_consumer_key": "dpf43f3p2l4k3l03", "oauth_token": "nnch734d00sl2jdk", "oauth_signature_method": "HMAC-SHA1",
		"oauth_timestamp": "1191242096", "oauth_nonce": "kllo9940pd9333jh", "oauth_version": "1.0",
	})
	want := "GET&http%3A%2F%2Fphotos.example.net%2Fphotos&file%3Dvacation.jpg%26oauth_consumer_key%3Ddpf43f3p2l4k3l03%26oauth_nonce%3Dkllo9940pd9333jh%26oauth_signature_method%3DHMAC-SHA1%26oauth_timestamp%3D1191242096%26oauth_token%3Dnnch734d00sl2jdk%26oauth_version%3D1.0%26size%3Doriginal"
	if got != want {
		t.Errorf("base string\n got %s\nwant %s", got, want)
	}
	// searchCriteria's brackets are encoded in the key.
	u, _ = url.Parse("https://shop.example.com/rest/V1/orders?searchCriteria%5BpageSize%5D=1")
	if s := BaseString("GET", u, nil); !strings.HasSuffix(s, "&searchCriteria%255BpageSize%255D%3D1") {
		t.Error(s)
	}
}
