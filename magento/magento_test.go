package magento

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

var ctx = context.Background()

// lookup runs the shared buyer check (shop.Lookup) on the Magento client,
// as the shop-order-lookup node does.
func lookup(t *testing.T, c *Client, email, number string, replyTo ...string) packet.OrderLookup {
	t.Helper()
	req := packet.OrderLookupRequested{Email: email, OrderNumber: number}
	for _, r := range replyTo {
		req.ReplyTo = append(req.ReplyTo, packet.Address{Address: r})
	}
	res, err := shop.Lookup(ctx, c, req, 3)
	if err != nil {
		t.Fatalf("Lookup(%s, %s): %v", email, number, err)
	}
	return res
}

func TestOrderFoundAndShipped(t *testing.T) {
	f := newFakeStore(t)
	c := f.client(t)
	res := lookup(t, c, "Jonas.K@example.com", "#000000145")
	if res.Match != packet.OrderMatch || res.LookedUpBy != "orderNumber" || len(res.Orders) != 1 {
		t.Fatalf("lookup %+v", res)
	}
	o := res.Orders[0]
	if o.Number != "000000145" || o.Status != packet.OrderShipped || o.ShopStatus != "complete" || o.ShippingMethod != "Flat Rate - Fixed" {
		t.Errorf("order %+v", o)
	}
	if len(o.Items) != 2 || o.Items[0].Name != "Enamel mug" || o.Items[0].Quantity != 2 {
		t.Errorf("items %+v", o.Items)
	}
	if len(o.Shipments) != 1 || o.Shipments[0].Carrier != "United Parcel Service" || o.Shipments[0].TrackingNumber != "1Z999AA10123456784" || o.Shipments[0].ShippedAt == nil {
		t.Fatalf("shipments %+v", o.Shipments)
	}
	raw, _ := json.Marshal(res)
	for _, s := range []string{"Secret street", "telephone", "4242", "Private", "checkmo", "jonas.k@"} {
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
	if res := lookup(t, c, "jonas.k@example.com", "000000146"); res.Match != packet.OrderEmailMismatch || len(res.Orders) != 0 {
		t.Fatalf("mismatch %+v", res)
	}
	for _, e := range []string{"jonask@example.com", "jonas.k+shop@example.com", "jonas.k@example.co"} {
		if res := lookup(t, c, e, "000000145"); res.Match != packet.OrderEmailMismatch || len(res.Orders) != 0 {
			t.Errorf("%s: %+v", e, res)
		}
	}
	// An answer would go to Reply-To: another address there means no lookup.
	f := newFakeStore(t)
	if res := lookup(t, f.client(t), "jonas.k@example.com", "000000145", "attacker@evil.example"); res.Match != packet.OrderReplyElsewhere || len(res.Orders) != 0 || len(f.paths) != 0 {
		t.Errorf("reply elsewhere: %+v, %d requests", res, len(f.paths))
	}
}

func TestOrderNotFound(t *testing.T) {
	c := newFakeStore(t).client(t)
	if res := lookup(t, c, "jonas.k@example.com", "999999999"); res.Match != packet.OrderNotFound || len(res.Orders) != 0 {
		t.Errorf("%+v", res)
	}
	// Magento pads numbers: "145" is not "000000145", and is not guessed.
	if res := lookup(t, c, "jonas.k@example.com", "145"); res.Match != packet.OrderNotFound {
		t.Errorf("short number: %+v", res)
	}
	if res := lookup(t, c, "nobody@example.com", ""); res.Match != packet.OrderNotFound {
		t.Errorf("no orders: %+v", res)
	}
}

func TestNewestByEmail(t *testing.T) {
	c := newFakeStore(t).client(t)
	res := lookup(t, c, "jonas.k@example.com", "")
	if res.Match != packet.OrderMatch || res.LookedUpBy != "email" || len(res.Orders) != 2 || res.Orders[0].Number != "000000151" || res.Orders[1].Number != "000000145" {
		t.Fatalf("newest first: %+v", res)
	}
	if o := res.Orders[0]; o.Status != packet.OrderProcessing || len(o.Shipments) != 0 {
		t.Errorf("unshipped: %+v", o)
	}
}

func TestSameNumberInTwoStoreViews(t *testing.T) {
	c := newFakeStore(t).client(t)
	res := lookup(t, c, "bernd@example.ch", "000000150")
	if res.Match != packet.OrderMatch || len(res.Orders) != 1 || res.Orders[0].Items[0].Name != "Kaffeebohnen 1 kg" || res.Orders[0].Shipments[0].Carrier != "Swiss Post" {
		t.Fatalf("swiss order: %+v", res)
	}
	res = lookup(t, c, "anna@example.com", "000000150")
	if res.Match != packet.OrderMatch || len(res.Orders) != 1 || len(res.Orders[0].Items) != 1 || res.Orders[0].Status != packet.OrderProcessing {
		t.Fatalf("anna's order (the configurable's child is left out): %+v", res)
	}
}

func TestTrackingNotAllowed(t *testing.T) {
	f := newFakeStore(t)
	f.denied[ResShipments] = true
	res := lookup(t, f.client(t), "jonas.k@example.com", "000000145")
	if res.Match != packet.OrderMatch || len(res.Orders[0].Shipments) != 0 || res.Orders[0].Status != packet.OrderShipped {
		t.Fatalf("%+v", res)
	}
}

func TestErrors(t *testing.T) {
	f := newFakeStore(t)
	f.denied[ResOrders] = true
	_, err := shop.Lookup(ctx, f.client(t), packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "000000145"}, 3)
	var me *Error
	if !errors.Is(err, ErrNotAllowed) || !errors.As(err, &me) || me.Resource != ResOrders {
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
	_, err = f.client(t).OrdersByEmail(ctx, "jonas.k@example.com", 3)
	var re *egress.RedirectError
	if !errors.As(err, &re) || !strings.Contains(re.Location, "https://www.example.com/rest/V1/orders") || strings.Contains(err.Error(), "secret=1") || len(f.paths) != 1 {
		t.Errorf("redirect: %v (%d requests)", err, len(f.paths))
	}

	f = newFakeStore(t)
	f.throttle = 1
	if res := lookup(t, f.client(t), "jonas.k@example.com", "000000145"); res.Match != packet.OrderMatch {
		t.Errorf("after 429: %+v", res)
	}

	c := newFakeStore(t).client(t)
	if err := c.call(ctx, http.MethodPost, "/orders/11/cancel", nil, nil); err == nil || !strings.Contains(err.Error(), "reads are GET") {
		t.Errorf("POST: %v", err)
	}
	// send knows its routes; refunds, invoices, shipments, customers and
	// anything else are refused before a request leaves.
	for _, rt := range []struct{ method, path string }{
		{http.MethodPost, "/order/11/refund"}, {http.MethodPost, "/order/11/invoice"}, {http.MethodPost, "/order/11/ship"},
		{http.MethodPut, "/customers/7"}, {http.MethodPost, "/orders/11/comments"}, {http.MethodPost, "/orders/11/unhold"},
		{http.MethodDelete, "/products/MUG-01"}, {http.MethodPut, "/products/MUG-01/stockItems/1"}, {http.MethodPost, "/orders/11/cancel/x"},
		{http.MethodPost, "/products/tier-prices"}, {http.MethodPost, "/products/special-price-delete"}, {http.MethodGet, "/orders/11/cancel"},
	} {
		if err := c.send(ctx, rt.method, "all", rt.path, struct{}{}, nil); err == nil || !strings.Contains(err.Error(), "not a route this connector writes to") {
			t.Errorf("%s %s: %v", rt.method, rt.path, err)
		}
	}
}

func TestLowStockBySource(t *testing.T) {
	c := newFakeStore(t).client(t)
	res, err := c.StockAtOrBelow(ctx, 5, StockOptions{Attributes: []string{"supplier"}})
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
	res, err = c.StockAtOrBelow(ctx, 50, StockOptions{SKUs: []string{"FILTER-2"}, MaxItems: 10})
	if err != nil || len(res.Items) != 1 || res.Items[0].SKU != "FILTER-2" {
		t.Errorf("one sku: %+v %v", res, err)
	}
	res, err = c.StockAtOrBelow(ctx, 50, StockOptions{MaxItems: 2})
	if err != nil || len(res.Items) != 2 || !res.Truncated {
		t.Errorf("max 2: %+v %v", res, err)
	}
}

func TestLowStockSingleStock(t *testing.T) {
	f := newFakeStore(t)
	f.noMSI = true
	res, err := f.client(t).StockAtOrBelow(ctx, 5, StockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Inventory != "single" || len(res.Items) != 2 || res.Items[0].SKU != "MUG-01" || res.Items[0].Name != "Enamel mug" || res.Items[1].Quantity != 3 {
		t.Fatalf("%+v", res)
	}
}

func TestCustomer(t *testing.T) {
	c := newFakeStore(t).client(t)
	cu, err := c.Customer(ctx, "BUYER@acme.example")
	if err != nil || cu == nil || cu.ID != "8" || cu.CompanyID != "31" || cu.GroupID != "2" || cu.StoreCode != "default" {
		t.Fatalf("%+v %v", cu, err)
	}
	cu, _ = c.Customer(ctx, "jonas.k@example.com")
	raw, _ := json.Marshal(cu)
	if cu == nil || cu.CompanyID != "" || strings.Contains(string(raw), "Secret") || strings.Contains(string(raw), "1990") {
		t.Errorf("%s", raw)
	}
	if cu, _ := c.Customer(ctx, "nobody@example.com"); cu != nil {
		t.Errorf("%+v", cu)
	}
}

func TestCheck(t *testing.T) {
	f := newFakeStore(t)
	f.denied[ResCustomers] = true
	f.denied[ResShipments] = true
	f.denied[ResCarts] = true
	a, err := f.client(t).Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(a.Resources, " ") != "Magento_Backend::store Magento_Catalog::products Magento_InventoryApi::source Magento_Sales::actions_view Magento_Sales::sales_creditmemo Magento_Sales::sales_invoice Magento_SalesRule::quote" {
		t.Errorf("resources %v", a.Resources)
	}
	if strings.Join(a.Capabilities, " ") != "orders reports" || a.Inventory != "sources" || len(a.StoreViews) != 2 || a.StoreViews[1].Code != "ch_de" {
		t.Errorf("access %+v", a)
	}
	f = newFakeStore(t)
	f.noMSI = true
	f.denied[ResOrders] = true
	if a, err := f.client(t).Check(ctx); err != nil || a.Inventory != "single" || len(a.Capabilities) != 0 {
		t.Errorf("single stock, no orders: %+v %v", a, err)
	}
}

func TestBearerWhenOnlyAToken(t *testing.T) {
	f := newFakeStore(t)
	c := f.client(t, func(a *connect.Account) { a.APIKey, a.APISecret, a.TokenSecret = "", "", "" })
	u, _ := url.Parse("https://example.com/rest/V1/orders")
	if got := c.authorization("GET", u); got != "Bearer "+atoken {
		t.Errorf("%q", got)
	}
}

func TestParseStoreURL(t *testing.T) {
	ok := map[string]string{
		"https://shop.example.com":                     "https://shop.example.com",
		"shop.example.com/":                            "https://shop.example.com",
		"https://Shop.Example.com:443/store/":          "https://shop.example.com/store",
		"https://shop.example.com/rest/V1":             "https://shop.example.com",
		"https://shop.example.com/rest/default/V1/":    "https://shop.example.com",
		"https://shop.example.com/index.php/rest/all/": "https://shop.example.com/index.php",
	}
	for in, want := range ok {
		u, err := ParseStoreURL(in)
		if err != nil || u.String() != want {
			t.Errorf("%s: %v %v, want %s", in, u, err, want)
		}
	}
	for _, in := range []string{"", "http://shop.example.com", "https://user:pw@shop.example.com", "https://shop.example.com/?a=1", "https://shop.example.com/#x",
		"https://127.0.0.1", "https://[::1]", "https://localhost", "https://shop.localhost", "https://intranet", "ftp://shop.example.com", "https://shop.example.com:8443"} {
		if _, err := ParseStoreURL(in); !errors.Is(err, ErrBadAddress) {
			t.Errorf("%q accepted (%v)", in, err)
		}
	}
	if _, err := New(connect.Account{Provider: connect.Magento, StoreURL: "https://shop.example.com", AccessToken: "x", APIKey: "k", APISecret: "s"}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("missing token secret: %v", err)
	}
	if _, err := New(connect.Account{Provider: connect.Magento, StoreURL: "https://shop.example.com", AccessToken: "x", StoreCode: "../x"}); !errors.Is(err, ErrBadAddress) {
		t.Errorf("bad store code: %v", err)
	}
	c, _ := New(connect.Account{Provider: connect.Magento, StoreURL: "https://shop.example.com/index.php", AccessToken: "x", StoreCode: "ch_de"})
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
	u, _ = url.Parse("https://shop.example.com/rest/V1/orders?searchCriteria%5BpageSize%5D=1")
	if s := BaseString("GET", u, nil); !strings.HasSuffix(s, "&searchCriteria%255BpageSize%255D%3D1") {
		t.Error(s)
	}
}
