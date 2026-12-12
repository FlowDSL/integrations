package magento

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shopops"
)

var (
	dec1  = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	dec12 = time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
)

// noLeak fails when a packet carries anything from the orders' customer,
// address or payment fields.
func noLeak(t *testing.T, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	for _, s := range []string{"Secret street", "4242", "Private", "jonas.k@", "anna@", "other.person@", "+000"} {
		if strings.Contains(string(b), s) {
			t.Errorf("packet carries %q: %s", s, b)
		}
	}
}

func TestShippingDigest(t *testing.T) {
	f := newFakeStore(t)
	c := f.client(t)
	d, err := shopops.ShippingDigest(ctx, c, dec1, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Open and processing: 000000146 (FILTER-2), 000000150 (T-shirt; its
	// child line is skipped), 000000151 (MUG-01).
	if d.ToShip != 3 || len(d.ToPick) != 3 {
		t.Fatalf("to ship %d, pick %+v", d.ToShip, d.ToPick)
	}
	if len(d.Shipped) != 2 || d.Shipped[0].OrderNumber != "000000145" || !d.Shipped[0].Tracked || d.Shipped[0].Carriers[0] != "United Parcel Service" || d.Shipped[1].OrderNumber != "000000150" {
		t.Errorf("shipped %+v", d.Shipped)
	}
	noLeak(t, d)
	if strings.Contains(mustJSON(d), "1Z999AA10123456784") {
		t.Error("tracking numbers stay out of the owner's digest")
	}

	// Without Magento_Sales::shipment the pick list still comes.
	f.denied[ResShipments] = true
	if _, err := shopops.ShippingDigest(ctx, c, dec1, dec12, 30*24*time.Hour); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("shipments not allowed: %v", err)
	}
}

func TestPartlyShippedLeavesWhatIsLeft(t *testing.T) {
	f := newFakeStore(t)
	f.orders = []map[string]any{order(16, "000000160", "processing", "processing", "x@example.com", "X", "EUR", "40", 1, "Default Store View",
		item("MUG-01", "Enamel mug", 3, 2, 0, "10", nil), item("BEAN-1K", "Coffee beans 1 kg", 1, 1, 0, "10", nil))}
	d, err := shopops.ShippingDigest(ctx, f.client(t), dec1, dec12, 30*24*time.Hour)
	if err != nil || d.ToShip != 1 || len(d.ToPick) != 1 || d.ToPick[0].SKU != "MUG-01" || d.ToPick[0].Quantity != 1 {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestRefundsToMake(t *testing.T) {
	f := newFakeStore(t)
	f.memos = []map[string]any{
		{"entity_id": 1, "increment_id": "C000001", "order_id": 11, "created_at": "2026-12-06 09:00:00", "state": 2, "grand_total": "19.95", "order_currency_code": "eur"},
		{"entity_id": 2, "increment_id": "C000002", "order_id": 14, "created_at": "2026-12-11 09:00:00", "state": 1, "grand_total": "54.50", "order_currency_code": "chf"},
	}
	c := f.client(t)
	until := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	r, err := shopops.RefundsToMake(ctx, c, until.Add(-24*time.Hour), until, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if r.ReturnsSupported || len(r.ToRefund) != 0 {
		t.Errorf("Open Source has no returns: %+v", r)
	}
	if len(r.OpenMemos) != 1 || r.OpenMemos[0].OrderNumber != "000000150" || r.OpenMemos[0].Total.Currency != "CHF" {
		t.Errorf("open memos %+v", r.OpenMemos)
	}
	if len(r.Made) != 1 || len(r.MadeTotals) != 1 || r.MadeTotals[0].Amount != "54.50" {
		t.Errorf("made %+v totals %+v", r.Made, r.MadeTotals)
	}

	// Adobe Commerce: a received return with a refund made after it is
	// covered; one without is to refund.
	f.returns = []map[string]any{
		{"entity_id": 1, "increment_id": "R000001", "order_increment_id": "000000145", "status": "received", "date_requested": "2026-12-05 10:00:00"},
		{"entity_id": 2, "increment_id": "R000002", "order_increment_id": "000000146", "status": "received", "date_requested": "2026-12-06 10:00:00"},
		{"entity_id": 3, "increment_id": "R000003", "order_increment_id": "000000151", "status": "pending", "date_requested": "2026-12-07 10:00:00"},
	}
	r, err = shopops.RefundsToMake(ctx, c, until.Add(-24*time.Hour), until, 30*24*time.Hour)
	if err != nil || !r.ReturnsSupported || len(r.ToRefund) != 1 || r.ToRefund[0].ID != "R000002" {
		t.Fatalf("to refund %+v %v", r.ToRefund, err)
	}

	f.denied[ResCreditMemos] = true
	if _, err := shopops.RefundsToMake(ctx, c, dec1, until, time.Hour); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("credit memos not allowed: %v", err)
	}
}

func TestInvoicesOnlyTheAskersOrder(t *testing.T) {
	f := newFakeStore(t)
	f.invoices = []map[string]any{
		{"entity_id": 1, "increment_id": "100000013", "order_id": 13, "created_at": "2026-12-03 11:00:00", "state": 2, "grand_total": "30.00", "subtotal": "25.21", "tax_amount": "4.79", "shipping_amount": "0", "discount_amount": "0", "order_currency_code": "EUR",
			"items": []any{map[string]any{"sku": "CFG-TEE", "name": "T-shirt", "qty": 1, "price": "25.21", "row_total": "25.21", "order_item_id": 1}}},
		// The Swiss store's order with the same number, someone else's.
		{"entity_id": 2, "increment_id": "200000014", "order_id": 14, "created_at": "2026-12-04 11:00:00", "state": 2, "grand_total": "54.50", "order_currency_code": "CHF", "items": []any{}},
	}
	c := f.client(t)
	got, err := shopops.InvoiceLookup(ctx, c, packet.OrderLookupRequested{Email: "Anna@Example.com", OrderNumber: "000000150"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Match != packet.OrderMatch || len(got.Invoices) != 1 || got.Invoices[0].Number != "100000013" || got.Invoices[0].Status != packet.InvoicePaid || got.Invoices[0].Tax != "4.79" || got.Invoices[0].Discount != "" {
		t.Fatalf("%+v", got)
	}
	if strings.Contains(mustJSON(got), "200000014") || strings.Contains(mustJSON(got), "CHF") {
		t.Error("another customer's invoice leaked")
	}

	// Not the asker's order: nothing is read.
	n := len(f.paths)
	got, err = shopops.InvoiceLookup(ctx, c, packet.OrderLookupRequested{Email: "mallory@example.com", OrderNumber: "000000150"})
	if err != nil || got.Match != packet.OrderEmailMismatch || len(got.Invoices) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	for _, p := range f.paths[n:] {
		if strings.HasSuffix(p, "/invoices") {
			t.Error("invoices read for an order that isn't the asker's")
		}
	}

	// Not invoiced yet.
	got, err = shopops.InvoiceLookup(ctx, c, packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "000000151"})
	if err != nil || len(got.Invoices) != 0 || len(got.NotInvoiced) != 1 || got.NotInvoiced[0] != "000000151" {
		t.Fatalf("%+v %v", got, err)
	}

	f.denied[ResInvoices] = true
	if _, err := shopops.InvoiceLookup(ctx, c, packet.OrderLookupRequested{Email: "anna@example.com", OrderNumber: "000000150"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("invoices not allowed: %v", err)
	}
}

func TestSlowMovers(t *testing.T) {
	f := newFakeStore(t)
	for _, p := range f.products {
		p["price"] = map[string]string{"BEAN-1K": "49.99", "MUG-01": "19.95", "FILTER-2": "4.50"}[p["sku"].(string)]
	}
	got, err := shopops.SlowMovers(ctx, f.client(t), shopops.SlowRules{AtOrAbove: 10, MaxSold: 1, MaxItems: 10}, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), dec12)
	if err != nil {
		t.Fatal(err)
	}
	// MUG-01 in Zurich (12) sold 3; FILTER-2 (40) sold 1.
	if got.Checked != 2 || len(got.Items) != 1 || got.Items[0].SKU != "FILTER-2" || got.Items[0].Sold != 1 || got.Items[0].Value == nil || got.Items[0].Value.Amount != "180.00" || got.SalesTruncated {
		t.Fatalf("%+v", got)
	}

	// Single stock: everything is read through the low-stock route and
	// filtered here.
	f.noMSI = true
	got, err = shopops.SlowMovers(ctx, f.client(t), shopops.SlowRules{AtOrAbove: 10, MaxSold: 5, MaxItems: 10}, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), dec12)
	if err != nil || len(got.Items) != 1 || got.Items[0].SKU != "FILTER-2" || got.Items[0].Quantity != 40 {
		t.Fatalf("single stock %+v %v", got, err)
	}
}

func TestCatalogGapsPerStoreView(t *testing.T) {
	f := newFakeStore(t)
	attrs := func(desc string) []any {
		return []any{map[string]any{"attribute_code": "description", "value": desc}, map[string]any{"attribute_code": "meta_title", "value": "x"}}
	}
	img := []any{map[string]any{"media_type": "image", "file": "/m/u/mug.jpg", "disabled": false}}
	f.products = []map[string]any{
		{"id": 101, "sku": "BEAN-1K", "name": "Coffee beans 1 kg", "price": 49.99, "status": 1, "visibility": 4, "type_id": "simple", "weight": 1, "media_gallery_entries": img, "custom_attributes": attrs("<p>Fresh beans.</p>")},
		{"id": 102, "sku": "MUG-01", "name": "Enamel mug", "price": 19.95, "status": 1, "visibility": 4, "type_id": "simple", "weight": 0.3, "media_gallery_entries": []any{map[string]any{"media_type": "image", "disabled": true}}, "custom_attributes": attrs("A mug.")},
		{"id": 103, "sku": "FILTER-2", "name": "Paper filters", "price": 4.5, "status": 1, "visibility": 4, "type_id": "simple", "media_gallery_entries": img, "custom_attributes": attrs("<p> </p>")},
		{"id": 104, "sku": "GIFT-25", "name": "Gift card", "price": 25, "status": 1, "visibility": 4, "type_id": "virtual", "media_gallery_entries": img, "custom_attributes": attrs("A card.")},
		{"id": 105, "sku": "OLD-1", "name": "Old", "status": 2, "visibility": 4, "type_id": "simple", "custom_attributes": []any{}},
	}
	rules := shopops.GapRules{Require: []string{packet.GapDescription, packet.GapImage, packet.GapWeight, packet.GapPrice}}
	got, err := shopops.CatalogGaps(ctx, f.client(t), rules, []string{"default", "ch_de"}, dec12)
	if err != nil {
		t.Fatal(err)
	}
	// Per view: MUG-01 (disabled image), FILTER-2 (empty description, no
	// weight); the gift card needs no weight; OLD-1 is disabled.
	if got.Checked != 8 || len(got.Products) != 4 || got.ByField[packet.GapImage] != 2 || got.ByField[packet.GapWeight] != 2 || got.ByField[packet.GapDescription] != 2 {
		t.Fatalf("%+v", got)
	}
	if got.Products[2].StoreView != "ch_de" {
		t.Errorf("store view %+v", got.Products[2])
	}
	views := strings.Join(f.views, ",")
	if !strings.Contains(views, "default") || !strings.Contains(views, "ch_de") {
		t.Errorf("store views asked: %s", views)
	}
	if _, _, err := f.client(t).CatalogPage(ctx, "../admin", 1, 10); !errors.Is(err, ErrBadAddress) {
		t.Errorf("bad store code: %v", err)
	}
}

func TestCouponCheck(t *testing.T) {
	f := newFakeStore(t)
	// Two orders with WELCOME10: one guest, one by an account made the day
	// before (customer 9).
	f.orders[1]["coupon_code"], f.orders[1]["discount_amount"], f.orders[1]["subtotal"], f.orders[1]["customer_is_guest"] = "WELCOME10", json.Number("-6.00"), json.Number("12.00"), 1
	f.orders[4]["coupon_code"], f.orders[4]["discount_amount"], f.orders[4]["subtotal"], f.orders[4]["customer_id"] = "welcome10", json.Number("-2.00"), json.Number("19.95"), 9
	f.customers = append(f.customers, map[string]any{"id": 9, "email": "new@example.com", "created_at": "2026-12-04 20:00:00"})
	f.coupons = []map[string]any{{"coupon_id": 1, "rule_id": 3, "code": "WELCOME10", "usage_limit": 10, "usage_per_customer": 1, "times_used": 9}}
	f.rules = []map[string]any{{"rule_id": 3, "name": "Welcome offer"}}
	rules := shopops.CouponRules{NewAccountDays: 2, MaxNewAccounts: 1, MaxDiscountPercent: 30, NearLimitPercent: 80}
	got, err := shopops.CouponCheck(ctx, f.client(t), rules, dec1, dec12)
	if err != nil {
		t.Fatal(err)
	}
	if got.WithCoupon != 2 || len(got.Coupons) != 1 || !got.LimitsKnown || got.Flagged != 1 {
		t.Fatalf("%+v", got)
	}
	u := got.Coupons[0]
	if u.Orders != 2 || u.Guests != 1 || u.NewAccounts != 1 || u.TopDiscountPercent != 50 || u.Rule != "Welcome offer" || u.Discounts[0].Amount != "8.00" ||
		strings.Join(u.Reasons, ",") != "new_accounts,discount_above_limit,near_usage_limit" {
		t.Errorf("%+v", u)
	}
	noLeak(t, got)

	// Sales rules are required (the coupons' limits); customers are optional.
	f.denied[ResSalesRules] = true
	if _, err := shopops.CouponCheck(ctx, f.client(t), rules, dec1, dec12); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("sales rules not allowed: %v", err)
	}
}

func TestCartsLeft(t *testing.T) {
	f := newFakeStore(t)
	cart := func(id int, active, count int, updated string, guest int, cust any, items ...any) map[string]any {
		return map[string]any{"id": id, "is_active": active, "items_count": count, "items_qty": count, "created_at": "2026-12-10 08:00:00", "updated_at": updated,
			"customer_is_guest": guest, "customer": cust, "currency": map[string]any{"quote_currency_code": "EUR"}, "items": items,
			"customer_email": "shopper@example.com", "billing_address": map[string]any{"street": []any{"Secret street 1"}}}
	}
	ci := func(sku, name string, qty int, price string) map[string]any {
		return map[string]any{"sku": sku, "name": name, "qty": qty, "price": json.Number(price)}
	}
	f.carts = []map[string]any{
		cart(1, 1, 2, "2026-12-11 12:00:00", 0, map[string]any{"id": 7, "email": "jonas.k@example.com"}, ci("BEAN-1K", "Coffee beans 1 kg", 1, "49.99"), ci("MUG-01", "Enamel mug", 1, "19.95")),
		cart(2, 1, 1, "2026-12-11 13:00:00", 1, map[string]any{}, ci("MUG-01", "Enamel mug", 2, "19.95")),
		cart(3, 0, 1, "2026-12-11 14:00:00", 1, nil, ci("MUG-01", "Enamel mug", 1, "19.95")), // ordered
		cart(4, 1, 1, "2026-12-09 14:00:00", 1, nil, ci("MUG-01", "Enamel mug", 1, "19.95")), // too old
	}
	got, err := shopops.CartsLeftBehind(ctx, f.client(t), time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), dec12, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 2 || got.Registered != 1 || got.Totals[0].Amount != "109.84" || got.Carts[0].ID != "1" || got.Carts[0].Value.Amount != "69.94" || got.TopItems[0].SKU != "MUG-01" || got.TopItems[0].Quantity != 3 {
		t.Fatalf("%+v", got)
	}
	noLeak(t, got)
	if strings.Contains(mustJSON(got), "shopper@") {
		t.Error("a shopper's email leaked")
	}
	got, _ = shopops.CartsLeftBehind(ctx, f.client(t), time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), dec12, "50", 10)
	if got.Count != 1 {
		t.Errorf("min value: %+v", got)
	}
	f.denied[ResCarts] = true
	if _, err := shopops.CartsLeftBehind(ctx, f.client(t), dec1, dec12, "", 10); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("carts not allowed: %v", err)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
