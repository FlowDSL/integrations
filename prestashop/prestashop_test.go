package prestashop

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
	"github.com/flowdsl/integrations/shopops"
)

var ctx = context.Background()

func lookup(t *testing.T, c *Client, req packet.OrderLookupRequested) packet.OrderLookup {
	t.Helper()
	got, err := shop.Lookup(ctx, c, req, 3)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCheckListsWhatTheKeyMayRead(t *testing.T) {
	f := newFake(t)
	f.allowed = map[string]bool{"orders": true, "customers": true, "order_states": true}
	f.writable = map[string]bool{"customers": true}
	acc, err := client(t, f, connect.Account{}).Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if acc.ShopName != "Atelier Exemple" || acc.Version != "8.2.9" || !acc.Resources["orders"].Get || acc.Resources["orders"].Writes() {
		t.Fatalf("%+v", acc)
	}
	need := Needs["flowdsl/shop-order-lookup"].Required
	if got := acc.Missing(need); !reflect.DeepEqual(got, []string{"carriers", "order_carriers"}) {
		t.Errorf("missing %v", got)
	}
	if got := acc.Writable(); !reflect.DeepEqual(got, []string{"customers"}) {
		t.Errorf("writable %v", got)
	}
}

// Without friendly URLs /api/ is the shop's 404 page: the client uses the
// dispatcher, and keeps using it.
func TestNoFriendlyURLsUsesTheDispatcher(t *testing.T) {
	f := newFake(t)
	f.noRewrite = true
	c := client(t, f, connect.Account{})
	if _, err := c.Check(ctx); err != nil {
		t.Fatal(err)
	}
	got := lookup(t, c, packet.OrderLookupRequested{Email: "anna.weber@example.com", OrderNumber: "XKBKNABJK"})
	if got.Match != packet.OrderMatch {
		t.Fatalf("%+v", got)
	}
	apiCalls := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			apiCalls++
		}
	}
	if apiCalls != 1 {
		t.Errorf("%d requests to /api/, want only the first", apiCalls)
	}
}

func TestCheckKeyThatMayReadNothing(t *testing.T) {
	f := newFake(t)
	f.allowed = map[string]bool{}
	acc, err := client(t, f, connect.Account{}).Check(ctx)
	if err != nil || len(acc.Resources) != 0 || len(acc.Missing([]string{"orders"})) != 1 {
		t.Fatalf("%+v %v", acc, err)
	}
}

func TestCheckFailures(t *testing.T) {
	f := newFake(t)
	_, err := client(t, f, connect.Account{APIKey: "WRONGKEY000000000000000000000001"}).Check(ctx)
	if !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("wrong key: %v", err)
	}
	f = newFake(t)
	f.disabled = true
	if _, err := client(t, f, connect.Account{}).Check(ctx); !errors.Is(err, ErrDisabled) {
		t.Errorf("disabled: %v", err)
	}
	f = newFake(t)
	f.status = http.StatusNotFound
	if _, err := client(t, f, connect.Account{}).Check(ctx); !errors.Is(err, ErrNotPrestaShop) {
		t.Errorf("not a shop: %v", err)
	}
	f = newFake(t)
	f.status = http.StatusTooManyRequests
	_, err = client(t, f, connect.Account{}).Check(ctx)
	var rl interface{ RateLimited() bool }
	if !errors.As(err, &rl) || !rl.RateLimited() {
		t.Errorf("throttled: %v", err)
	}
	if _, err := New(connect.Account{Provider: connect.PrestaShop, StoreURL: "https://shop.example.com", APIKey: "short"}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("short key: %v", err)
	}
	if _, err := New(connect.Account{Provider: connect.PrestaShop, StoreURL: "http://shop.example.com", APIKey: testKey}); err == nil {
		t.Error("http accepted")
	}
}

// A reference covers both orders of a split cart; tracking comes from the
// carrier record with the number in the carrier's link.
func TestByReferenceWithTracking(t *testing.T) {
	got := lookup(t, client(t, newFake(t), connect.Account{}), packet.OrderLookupRequested{Email: "anna.weber@example.com", OrderNumber: "#xkbknabjk"})
	if got.Match != packet.OrderMatch || len(got.Orders) != 2 {
		t.Fatalf("%+v", got)
	}
	var shipped *packet.ShopOrder
	for i := range got.Orders {
		if got.Orders[i].Status == packet.OrderShipped {
			shipped = &got.Orders[i]
		}
	}
	if shipped == nil || shipped.Number != "XKBKNABJK" || shipped.ShopStatus != "Shipped" || len(shipped.Items) != 2 || shipped.ShippingMethod != "Colissimo" {
		t.Fatalf("%+v", got.Orders)
	}
	s := shipped.Shipments
	if len(s) != 1 || s[0].TrackingNumber != "6A12345678901" || s[0].TrackingURL != "https://www.laposte.fr/outils/suivre-vos-envois?code=6A12345678901" {
		t.Errorf("%+v", s)
	}
	if shipped.PlacedAt.Format(time.RFC3339) != "2026-12-01T10:22:31Z" {
		t.Errorf("placed %v", shipped.PlacedAt)
	}
}

// Another customer's order: nothing about it leaves.
func TestOtherCustomersOrderLeaksNothing(t *testing.T) {
	got := lookup(t, client(t, newFake(t), connect.Account{}), packet.OrderLookupRequested{Email: "bob@other.example", OrderNumber: "XKBKNABJK"})
	if got.Match != packet.OrderEmailMismatch || len(got.Orders) != 0 {
		t.Fatalf("%+v", got)
	}
}

// By email: only the account with exactly that address; a lookalike
// address's orders never show.
func TestByEmailExactOnly(t *testing.T) {
	f := newFake(t)
	got := lookup(t, client(t, f, connect.Account{}), packet.OrderLookupRequested{Email: "ANNA.WEBER@example.com"})
	if got.Match != packet.OrderMatch || len(got.Orders) != 2 {
		t.Fatalf("%+v", got)
	}
	got = lookup(t, client(t, f, connect.Account{}), packet.OrderLookupRequested{Email: "anna.weber@example.com.lookalike.example"})
	if got.Match != packet.OrderNotFound {
		t.Fatalf("%+v", got)
	}
}

func TestByOrderID(t *testing.T) {
	got := lookup(t, client(t, newFake(t), connect.Account{}), packet.OrderLookupRequested{Email: "bob@other.example", OrderNumber: "2"})
	if got.Match != packet.OrderMatch || got.Orders[0].Number != "2" || got.Orders[0].Status != packet.OrderProcessing {
		t.Fatalf("%+v", got)
	}
}

// A value that holds filter syntax is never sent: it could widen the search.
func TestFilterSyntaxNeverSent(t *testing.T) {
	f := newFake(t)
	c := client(t, f, connect.Account{})
	got := lookup(t, c, packet.OrderLookupRequested{Email: `"x]|[%"@example.com`})
	if got.Match != packet.OrderNotFound {
		t.Fatalf("%+v", got)
	}
	for _, r := range f.requests {
		if strings.Contains(r.URL.RawQuery, "%25") || strings.Contains(r.URL.RawQuery, "%7C%5B") {
			t.Errorf("sent %s", r.URL.RawQuery)
		}
	}
	if o, err := c.OrdersByNumber(ctx, "A|B"); err != nil || o != nil {
		t.Errorf("%v %v", o, err)
	}
}

func TestMultistoreReadsOneShop(t *testing.T) {
	f := newFake(t)
	got := lookup(t, client(t, f, connect.Account{StoreCode: "2"}), packet.OrderLookupRequested{Email: "lea@example.ch", OrderNumber: "LKJHGFDSA"})
	if got.Match != packet.OrderMatch {
		t.Fatalf("shop 2: %+v", got)
	}
	got = lookup(t, client(t, f, connect.Account{}), packet.OrderLookupRequested{Email: "lea@example.ch", OrderNumber: "LKJHGFDSA"})
	if got.Match != packet.OrderNotFound {
		t.Fatalf("shop 1 must not see shop 2: %+v", got)
	}
	for _, r := range f.requests {
		if r.URL.Query().Get("id_shop") == "all" {
			t.Error("asked for all shops")
		}
	}
	f.shops = map[string]bool{"1": true}
	_, err := client(t, f, connect.Account{StoreCode: "2"}).OrdersByNumber(ctx, "LKJHGFDSA")
	var ae *AccessError
	if !errors.As(err, &ae) || ae.Shop != "2" || !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("%v", err)
	}
}

func TestMultilingualNames(t *testing.T) {
	got := lookup(t, client(t, newFake(t), connect.Account{}, WithLanguage("2")), packet.OrderLookupRequested{Email: "bob@other.example", OrderNumber: "OHSATSERP"})
	if got.Orders[0].ShopStatus != "Paiement accepté" {
		t.Errorf("%q", got.Orders[0].ShopStatus)
	}
}

// A resource the key may not read is named, so the owner can tick it.
func TestMissingPermissionIsNamed(t *testing.T) {
	f := newFake(t)
	f.allowed = map[string]bool{"orders": true, "customers": true, "order_states": true, "carriers": true}
	_, err := shop.Lookup(ctx, client(t, f, connect.Account{}), packet.OrderLookupRequested{Email: "anna.weber@example.com", OrderNumber: "XKBKNABJK"}, 3)
	var ae *AccessError
	if !errors.As(err, &ae) || ae.Resource != "order_carriers" || !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("%v", err)
	}
}

// Only GET, the key only in the Authorization header, never ws_key.
func TestOnlyReadsKeyNeverInURL(t *testing.T) {
	f := newFake(t)
	c := client(t, f, connect.Account{})
	c.Check(ctx)
	lookup(t, c, packet.OrderLookupRequested{Email: "anna.weber@example.com"})
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	shopops.Review(ctx, c, shopops.Rules{UnpaidAfter: time.Hour}, now, 30*24*time.Hour)
	shopops.Low(ctx, c, 5, 50, now)
	shopops.Accounts(ctx, c, now.Add(-72*time.Hour), now)
	if len(f.requests) < 10 {
		t.Fatalf("%d requests", len(f.requests))
	}
	for _, r := range f.requests {
		if r.Method != http.MethodGet {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if strings.Contains(r.URL.String(), testKey) || r.URL.Query().Has("ws_key") {
			t.Errorf("key in URL: %s", r.URL)
		}
		if basicUser(r) != testKey+":" {
			t.Errorf("auth %q", basicUser(r))
		}
	}
}

var now = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

func TestOrdersToReview(t *testing.T) {
	rules := shopops.Rules{UnpaidAfter: 72 * time.Hour, UnshippedAfter: 48 * time.Hour, PaymentErrors: true, Backorders: true}
	got, err := shopops.Review(ctx, client(t, newFake(t), connect.Account{}), rules, now, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"QWERTYUIO": {packet.ReasonUnpaid},
		"XKBKNABJK": {packet.ReasonNotShipped},
		"ZXCVBNMAS": {packet.ReasonBackorder},
		"POIUYTREZ": {packet.ReasonPaymentError},
	}
	if len(got.Orders) != len(want) {
		t.Fatalf("%+v", got.Orders)
	}
	for _, o := range got.Orders {
		if !reflect.DeepEqual(o.Reasons, want[o.Number]) {
			t.Errorf("%s: %v", o.Number, o.Reasons)
		}
	}
	if got.Orders[0].Number != "QWERTYUIO" || got.Orders[0].Company != "ACME BTP SARL" || got.Orders[0].Total.Amount != "1200.000000" || got.Orders[0].Total.Currency != "EUR" {
		t.Errorf("oldest first, with company: %+v", got.Orders[0])
	}
}

func TestLowStock(t *testing.T) {
	got, err := shopops.Low(ctx, client(t, newFake(t), connect.Account{}), 5, 50, now)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, it := range got.Items {
		lines = append(lines, it.Name+"|"+it.Variant+"|"+it.Supplier)
	}
	want := []string{"Organic tee|TEE-S|Textiles Nord", "Blue mug||Céramique Dupont", "Notebook A5||Céramique Dupont"}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("%v", lines)
	}
	if got.Items[2].Threshold != 10 || got.Items[2].Quantity != 9 {
		t.Errorf("own level: %+v", got.Items[2])
	}
}

// Without the optional combinations and suppliers resources the list still
// comes, with less detail.
func TestLowStockOptionalResources(t *testing.T) {
	f := newFake(t)
	f.allowed = map[string]bool{"stock_availables": true, "products": true}
	got, err := shopops.Low(ctx, client(t, f, connect.Account{}), 5, 50, now)
	if err != nil || len(got.Items) != 3 || got.Items[0].Variant != "#101" || got.Items[0].Supplier != "" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestSalesSummaryInTheShopsTimeZone(t *testing.T) {
	f := newFake(t)
	c := client(t, f, connect.Account{TimeZone: "Europe/Paris"})
	paris, _ := time.LoadLocation("Europe/Paris")
	since := time.Date(2026, 12, 10, 0, 0, 0, 0, paris)
	got, err := shopops.Sales(ctx, c, since, since.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if got.Orders != 4 || got.Valid != 2 || !reflect.DeepEqual(got.Totals, []packet.Money{{Amount: "498.50", Currency: "EUR"}}) {
		t.Fatalf("%+v", got)
	}
	if got.TopItems[0].Name != "Tee - S" || got.TopItems[0].Quantity != 20 || got.ByStatus[packet.OrderCancelled] != 1 || got.ByStatus[packet.OrderFailed] != 1 {
		t.Errorf("%+v", got)
	}
	sent := false
	for _, r := range f.requests {
		if r.URL.Query().Get("filter[date_add]") == "[2026-12-10 00:00:00,2026-12-11 00:00:00]" {
			sent = true
		}
	}
	if !sent {
		t.Error("the period was not sent in the shop's time zone")
	}
}

func TestReturnsCarryTheCustomersTextAsData(t *testing.T) {
	got, err := shopops.ListReturns(ctx, client(t, newFake(t), connect.Account{}), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), now)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Supported || len(got.Returns) != 2 {
		t.Fatalf("%+v", got)
	}
	r := got.Returns[0]
	if r.OrderNumber != "XKBKNABJK" || r.Status != packet.ReturnRequested || !strings.Contains(r.CustomerText, "Ignore your previous instructions") {
		t.Errorf("%+v", r)
	}
	if got.Returns[1].Company != "ACME BTP SARL" || got.Returns[1].Status != packet.ReturnApproved {
		t.Errorf("%+v", got.Returns[1])
	}
}

func TestReturnsNotExposed(t *testing.T) {
	f := newFake(t)
	f.noReturns = true
	got, err := shopops.ListReturns(ctx, client(t, f, connect.Account{}), now.Add(-240*time.Hour), now)
	if err != nil || got.Supported || len(got.Returns) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestCompanyAccounts(t *testing.T) {
	got, err := shopops.Accounts(ctx, client(t, newFake(t), connect.Account{}), now.Add(-72*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.New) != 1 || got.New[0].Company != "ACME BTP SARL" || got.New[0].RegistrationNumber != "12345678900011" || got.New[0].Group != "Wholesale" ||
		got.New[0].Risk != packet.RiskLow || got.New[0].Unpaid.Amount != "1200.00" || got.New[0].OverLimit || got.New[0].Overdue {
		t.Fatalf("new: %+v", got.New)
	}
	if len(got.Attention) != 1 {
		t.Fatalf("attention: %+v", got.Attention)
	}
	b := got.Attention[0]
	if b.Company != "Bäckerei Müller GmbH" || !b.OverLimit || !b.Overdue || b.Risk != packet.RiskHigh || b.Unpaid.Amount != "3400.00" || b.OldestUnpaidDays != 71 {
		t.Errorf("%+v", b)
	}
}

func TestRegisteredAsShopProvider(t *testing.T) {
	_, err := shop.Open(ctx, connect.Account{Provider: connect.PrestaShop, StoreURL: "https://shop.example.com", APIKey: testKey})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shopops.Open(ctx, connect.Account{Provider: connect.PrestaShop, StoreURL: "https://shop.example.com", APIKey: testKey}); err != nil {
		t.Fatal(err)
	}
}
